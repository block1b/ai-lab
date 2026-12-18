// plan/executor.go — DAG 执行器：拓扑分层并发、工具 timeout + 重试、失败隔离、断点续跑。
//
// 相对 stage4 planning.go 的升级：
//   - 串行 for → 同层并发（sync.WaitGroup，与 errgroup 等价，零新依赖）
//   - 每步独立 context timeout + 可重试错误分级重试，失败步骤隔离，不让整批失败
//   - 每完成一步就写 checkpoint；kill 进程后按 runID 续跑，已完成的步骤直接跳过
//   - 执行结果来自 ctx 里的独立 trace，不写闭包共享变量
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino/components/tool"
)

// execConfig 执行器的可注入依赖，全部离线可测。
type execConfig struct {
	Tools    map[string]tool.InvokableTool
	CP       CheckpointStore
	Timeout  time.Duration
	MaxRetry int
	Backoff  time.Duration

	Cache     ToolCache        // 工具结果缓存，nil 表示关闭；故障自动降级
	CacheTTL  time.Duration    // 缓存有效期
	CacheOnly map[string]bool  // 可缓存工具白名单，nil 表示全部确定性工具
}

// errClass / classify 与 stage5/middleware.go 同策略但内联自包含：
// transient 才重试，business/fatal 回填给汇总层，不机械重试。
type errClass string

const (
	classTransient errClass = "transient"
	classBusiness  errClass = "business"
	classFatal     errClass = "fatal"
)

func classify(err error) errClass {
	if err == nil {
		return classFatal
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return classTransient
	}
	var ne net.Error
	if errors.As(err, &ne) && (ne.Timeout() || ne.Temporary()) {
		return classTransient
	}
	s := strings.ToLower(err.Error())
	for _, kw := range []string{"429", "rate limit", "temporar", "timeout"} {
		if strings.Contains(s, kw) {
			return classTransient
		}
	}
	for _, kw := range []string{"校验", "参数", "invalid", "unknown tool"} {
		if strings.Contains(s, kw) {
			return classBusiness
		}
	}
	return classFatal
}

func isRetryable(err error) bool { return classify(err) == classTransient }

// executeDAG 按拓扑层执行：同层并发；返回与输入 steps 顺序一致的结果切片。
// snap 为断点：Done 里已有的步骤直接复用（Cached），不重复调用工具。
func executeDAG(ctx context.Context, steps []Step, cfg execConfig, snap *StepSnapshot) ([]*StepResult, error) {
	layers, err := topoLayers(steps)
	if err != nil {
		return nil, err
	}
	t := traceFromCtx(ctx)
	results := make([]*StepResult, len(steps))
	index := make(map[string]int, len(steps))
	done := make(map[string]*StepResult, len(steps)) // 受 mu 保护的"已完成"集合，用于断点与状态判断
	status := make(map[string]string, len(steps))    // id -> ok / fail
	for i, s := range steps {
		index[s.ID] = i
	}
	if snap != nil {
		for id, r := range snap.Done {
			i, ok := index[id]
			if !ok {
				continue
			}
			cp := *r
			cp.Skipped = false
			results[i] = &cp
			done[id] = &cp
			if cp.Error != "" {
				status[id] = "fail"
			} else {
				status[id] = "ok"
			}
			t.add(PlanEvent{Phase: "checkpoint", Name: id, Tool: r.Tool, Cached: true})
		}
	}

	for _, layer := range layers {
		batch := make([]int, 0, len(layer))
		resolvedArgs := make(map[int]string, len(layer)) // 插值结果在同层 goroutine 启动前算好，避免并发读 done
		for _, s := range layer {
			i := index[s.ID]
			if results[i] != nil { // 断点命中
				continue
			}
			blocked := false // 依赖任一失败 → 跳过，不调用工具
			for _, dep := range s.DependsOn {
				if status[dep] != "ok" {
					blocked = true
					break
				}
			}
			if blocked {
				results[i] = &StepResult{StepID: s.ID, Tool: s.Tool, Skipped: true,
					Error: "依赖步骤失败或跳过"}
				status[s.ID] = "fail"
				done[s.ID] = results[i]
				t.add(PlanEvent{Phase: "step", Name: s.ID, Tool: s.Tool, Error: "skipped"})
				continue
			}
			// 数据依赖：把 {{stepID.field}} 换成上游真实输出。此时上一层已结束，
			// done 只由本循环读取，无并发写。解析失败按业务错误隔离，不调用工具。
			args, err := resolveArgs(s.Args, done)
			if err != nil {
				results[i] = &StepResult{StepID: s.ID, Tool: s.Tool,
					Error: fmt.Sprintf("(%s) %v", classBusiness, err)}
				status[s.ID] = "fail"
				done[s.ID] = results[i]
				t.add(PlanEvent{Phase: "step", Name: s.ID, Tool: s.Tool, Error: err.Error()})
				continue
			}
			resolvedArgs[i] = args
			batch = append(batch, i)
		}

		// 同层并发：WaitGroup 等价于 errgroup，但不需要引入 golang.org/x/sync。
		var wg sync.WaitGroup
		var mu sync.Mutex
		for _, i := range batch {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				s := steps[idx]
				s.Args = resolvedArgs[idx] // 用插值后的参数执行与记账
				r := runOneStep(ctx, s, cfg)
				t.add(PlanEvent{Phase: "step", Name: s.ID, Tool: s.Tool, Args: truncatePlan(s.Args, 160),
					Duration: time.Duration(r.Duration), Error: r.Error, Cached: r.Cached})

				mu.Lock()
				results[idx] = r
				done[s.ID] = r
				if r.Error != "" {
					status[s.ID] = "fail"
				} else {
					status[s.ID] = "ok"
				}
				// 每步完成即写断点：持锁构造快照再 Save，避免并发读写 results/done。
				if cfg.CP != nil {
					_ = cfg.CP.Save(ctx, snapshotOf(snap, steps, done))
				}
				mu.Unlock()
			}(i)
		}
		wg.Wait()
	}
	return results, nil
}

// runOneStep 单步执行：timeout + transient 重试；错误一律转成 StepResult.Error，
// 不返回 error 中断整批（失败隔离）。
func runOneStep(ctx context.Context, s Step, cfg execConfig) *StepResult {
	started := time.Now()
	r := &StepResult{StepID: s.ID, Tool: s.Tool}
	imp, ok := cfg.Tools[s.Tool]
	if !ok {
		r.Error = fmt.Sprintf("未知工具 %s", s.Tool)
		r.Duration = time.Since(started).Nanoseconds()
		return r
	}

	// 缓存查询：只缓存确定性只读工具；命中直接返回，错误结果永不入缓存。
	ck := ""
	if cfg.Cache != nil && cacheableTool(s.Tool, cfg.CacheOnly) {
		ck = cacheKey(s.Tool, s.Args)
		if hit, hitOK := cfg.Cache.Get(ctx, ck); hitOK {
			r.Output, r.Cached = hit, true
			r.Duration = time.Since(started).Nanoseconds()
			return r
		}
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	var out string
	var err error
	for attempt := 0; attempt <= cfg.MaxRetry; attempt++ {
		callCtx, cancel := context.WithTimeout(ctx, timeout)
		out, err = imp.InvokableRun(callCtx, s.Args)
		cancel()
		if err == nil || !isRetryable(err) {
			break
		}
		if attempt < cfg.MaxRetry && cfg.Backoff > 0 {
			time.Sleep(cfg.Backoff)
		}
	}
	if err != nil {
		r.Error = fmt.Sprintf("(%s) %v", classify(err), err)
	} else {
		r.Output = out
		if ck != "" {
			cfg.Cache.Set(ctx, ck, out, cfg.CacheTTL)
		}
	}
	r.Duration = time.Since(started).Nanoseconds()
	return r
}

// snapshotOf 由当前 done 集合构造断点快照。base 提供 RunID / Question。
func snapshotOf(base *StepSnapshot, steps []Step, done map[string]*StepResult) *StepSnapshot {
	s := &StepSnapshot{
		Steps: append([]Step(nil), steps...),
		Done:  make(map[string]*StepResult, len(done)),
	}
	if base != nil {
		s.RunID, s.Question = base.RunID, base.Question
	}
	for id, r := range done {
		cp := *r
		s.Done[id] = &cp
	}
	return s
}
