// plan/selftest.go — 离线自测（零成本）：覆盖方案二全部验收点。
//
// 不调用任何真实模型，用注入的 planFn/sumFn 和假工具跑通完整图，
// 验证：DAG 校验、拓扑并发、失败隔离、checkpoint 续跑、trace 并发不串、
// 事实核验拒答、结构化规划解析。
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

func planSelfTest() bool {
	ok := true
	check := func(name string, pass bool, detail string) {
		if pass {
			fmt.Printf("[%s] OK %s\n", name, detail)
		} else {
			fmt.Printf("[%s] FAIL %s\n", name, detail)
			ok = false
		}
	}

	// 1. DAG 校验：环、重复 ID、未知工具、悬空依赖
	cyclic := []Step{
		{ID: "a", Tool: "get_metric", DependsOn: []string{"b"}},
		{ID: "b", Tool: "get_metric", DependsOn: []string{"a"}},
	}
	check("DAG环检测", validateDAG(cyclic) != nil, "环被拒绝")
	good := []Step{
		{ID: "s1", Tool: "get_metric", Args: `{}`},
		{ID: "s2", Tool: "growth_rate", Args: `{}`, DependsOn: []string{"s1"}},
		{ID: "s3", Tool: "rag_search", Args: `{}`},
	}
	check("DAG合法", validateDAG(good) == nil, "合法图通过")
	badTool := []Step{{ID: "x", Tool: "no_such_tool", Args: `{}`}}
	check("工具白名单", validateDAG(badTool) != nil, "未知工具被拒绝")

	// 2. 拓扑分层：s1/s3 同层可并发，s2 在下一层
	layers, err := topoLayers(good)
	layerOK := err == nil && len(layers) == 2 && len(layers[0]) == 2 && len(layers[1]) == 1
	check("拓扑分层", layerOK, fmt.Sprintf("层数=%d", len(layers)))

	// 3. Structured Output 解析：从 submit_plan 的 ToolCall 取 arguments，不读正文
	planArgs := `{"steps":[{"id":"s1","tool":"get_metric","args":"{}"},` +
		`{"id":"s2","tool":"rag_search","args":"{}","depends_on":["s1"]}]}`
	msg := schema.AssistantMessage("随便写的正文JSON {\"steps\":[]}", []schema.ToolCall{
		{Function: schema.FunctionCall{Name: "submit_plan", Arguments: planArgs}},
	})
	steps, err := extractPlan(msg)
	check("结构化规划解析", err == nil && len(steps) == 2, "只读 ToolCalls，正文噪音无效")
	noTool := schema.AssistantMessage(`{"steps":[]}`, nil)
	_, err = extractPlan(noTool)
	check("缺少工具调用拒绝", err != nil, "未调用 submit_plan 被拒")

	// 4. 假工具 + 并发执行 + 失败隔离
	tools := fakeTools()
	cfg := execConfig{Tools: tools, CP: newMemCheckpoint(), Timeout: time.Second, MaxRetry: 0}
	tr := newPlanTrace("selftest-exec", &usageAccum{})
	ctx := withTrace(context.Background(), tr)
	failSteps := []Step{
		{ID: "ok1", Tool: "get_metric", Args: `{"year":2024,"metric":"revenue"}`},
		{ID: "bad", Tool: "growth_rate", Args: `{"previous":0}`}, // 业务错误 → 失败
		{ID: "down", Tool: "rag_search", Args: `{}`, DependsOn: []string{"bad"}}, // 依赖失败 → 跳过
		{ID: "ok2", Tool: "calculate", Args: `{"expression":"1+2"}`},
	}
	results, err := executeDAG(ctx, failSteps, cfg, nil)
	isoOK := err == nil && len(results) == 4 &&
		results[0].Error == "" && results[1].Error != "" &&
		results[2].Skipped && results[3].Error == ""
	check("失败隔离", isoOK, "失败步骤与下游跳过不影响其他步骤")

	// 5. checkpoint 续跑：第一次执行后，第二次全部命中缓存不再调用工具
	cpDir := filepath.Join(os.TempDir(), "plan-selftest-cp")
	_ = os.RemoveAll(cpDir)
	cp, cpErr := newFileCheckpoint(cpDir)
	if cpErr != nil {
		check("checkpoint落盘", false, cpErr.Error())
		return ok
	}
	cfgCP := execConfig{Tools: tools, CP: cp, Timeout: time.Second, MaxRetry: 0}
	snap := &StepSnapshot{RunID: "resume-1", Question: "q", Done: map[string]*StepResult{}}
	one := []Step{{ID: "s1", Tool: "get_metric", Args: `{"year":2024,"metric":"revenue"}`}}
	_, _ = executeDAG(withTrace(context.Background(), newPlanTrace("resume-1", nil)), one, cfgCP, snap)
	saved, err := cp.Load(context.Background(), "resume-1")
	resumeOK := err == nil && saved != nil && saved.Done["s1"] != nil
	check("checkpoint落盘", resumeOK, "runID 为 key 写入文件")
	if resumeOK {
		tr2 := newPlanTrace("resume-2", nil)
		results2, _ := executeDAG(withTrace(context.Background(), tr2), one, cfgCP, saved)
		cached := false
		for _, e := range tr2.snapshot() {
			if e.Phase == "checkpoint" && e.Cached {
				cached = true
			}
		}
		check("断点续跑", len(results2) == 1 && results2[0].Output != "" && cached,
			"已完成步骤命中 checkpoint 缓存，不重复执行")
	}

	// 6. 事实核验：编造数字被拦截
	refs := []*StepResult{{StepID: "s1", Output: "2024 年营收 12.8 亿元"}}
	unbacked, err := verifyFacts("营收 12.8 亿元，净利润 99 亿元", refs)
	check("事实核验", err == nil && len(unbacked) == 1 && unbacked[0] == "99", "无依据数字被识别")

	// 7. trace 并发隔离：20 个并发 run 各自 trace，事件数互不串
	checkConcurrentTraces(check)

	// 8. 完整图：注入 planFn/sumFn，验证 plan→execute→summarize→verify 串通
	rc := runConfig{
		Tools: tools, CP: newMemCheckpoint(), Usage: &usageAccum{},
		Timeout: time.Second,
		planFn: func(_ context.Context, _ string) ([]Step, error) {
			return []Step{{ID: "s1", Tool: "get_metric", Args: `{"year":2024,"metric":"revenue"}`}}, nil
		},
		sumFn: func(_ context.Context, _ string, results []*StepResult) (string, error) {
			return "2024 年营收 12.8 亿元", nil
		},
	}
	reply, trace, err := run(context.Background(), rc, "e2e-1", "2024营收")
	e2eOK := err == nil && !reply.Refused && reply.Answer != "" && len(trace.snapshot()) >= 2
	check("完整图链路", e2eOK, "plan→execute→summarize→verify 串通")

	// 9. 汇总编造数字 → 拒答出口
	rc.sumFn = func(_ context.Context, _ string, _ []*StepResult) (string, error) {
		return "营收 9999 亿元", nil
	}
	reply2, _, err := run(context.Background(), rc, "e2e-2", "2024营收")
	check("事实核验拒答", err == nil && reply2.Refused && len(reply2.Unbacked) > 0, "编造数字触发拒答")

	// 10. 工具结果缓存：同参跨 run 命中，不再调用工具
	cache := newMemCache(32)
	cacheCfg := execConfig{Tools: tools, Cache: cache, CacheTTL: time.Minute, Timeout: time.Second}
	cacheStep := []Step{{ID: "c1", Tool: "calculate", Args: `{"expression":"6*7"}`}}
	_, _ = executeDAG(withTrace(context.Background(), newPlanTrace("cache-1", nil)), cacheStep, cacheCfg, nil)
	ctr := newPlanTrace("cache-2", nil)
	cacheResults, _ := executeDAG(withTrace(context.Background(), ctr), cacheStep, cacheCfg, nil)
	cacheHit := false
	for _, e := range ctr.snapshot() {
		if e.Cached {
			cacheHit = true
		}
	}
	check("工具结果缓存", len(cacheResults) == 1 && cacheResults[0].Cached && cacheHit,
		"同参跨 run 命中缓存，trace 标记 cached")

	// 11. SQL 断点（SQLite 方言）：落盘→回读→续跑命中
	sqlCP, sqlErr := openSQLiteCheckpoint("file:plan-selftest-sql.db?mode=memory&cache=shared")
	if sqlErr != nil {
		check("SQL断点", false, sqlErr.Error())
		return ok
	}
	defer sqlCP.Close()
	sqlCfg := execConfig{Tools: tools, CP: sqlCP, Timeout: time.Second, MaxRetry: 0}
	sqlStep := []Step{{ID: "q1", Tool: "get_metric", Args: `{"year":2024,"metric":"revenue"}`}}
	_, _ = executeDAG(withTrace(context.Background(), newPlanTrace("sql-1", nil)), sqlStep, sqlCfg,
		&StepSnapshot{RunID: "sql-run", Done: map[string]*StepResult{}})
	sqlSnap, sqlErr := sqlCP.Load(context.Background(), "sql-run")
	if sqlErr != nil || sqlSnap == nil || sqlSnap.Done["q1"] == nil {
		check("SQL断点", false, fmt.Sprintf("回读失败: %v", sqlErr))
		return ok
	}
	sqlTr := newPlanTrace("sql-2", nil)
	sqlResults, _ := executeDAG(withTrace(context.Background(), sqlTr), sqlStep, sqlCfg, sqlSnap)
	sqlCached := false
	for _, e := range sqlTr.snapshot() {
		if e.Phase == "checkpoint" && e.Cached {
			sqlCached = true
		}
	}
	check("SQL断点", len(sqlResults) == 1 && sqlCached, "SQLite 落盘续跑命中 checkpoint")

	// 12. 数据依赖：下游参数引用上游结构化输出（get_metric.value → growth_rate.current）
	depSteps := []Step{
		{ID: "m", Tool: "get_metric", Args: `{"year":2024,"metric":"revenue"}`},
		{ID: "g", Tool: "growth_rate", Args: `{"current":"{{m.value}}","previous":10}`, DependsOn: []string{"m"}},
	}
	depCfg := execConfig{Tools: tools, Timeout: time.Second, MaxRetry: 0}
	depResults, _ := executeDAG(withTrace(context.Background(), newPlanTrace("dep", nil)), depSteps, depCfg, nil)
	// revenue=12.8, previous=10 → 增长率 28.0%
	depOK := len(depResults) == 2 && depResults[0].Error == "" && depResults[1].Error == "" &&
		strings.Contains(depResults[1].Output, "28.0%")
	check("参数引用注入", depOK, "get_metric.value 注入 growth_rate.current，算出 28.0%")

	// 13. 中断→续跑闭环（方案 A）：第一次跑到中途 kill，第二次用同一 runID
	//     且 planFn 故意返回不同 steps，验证复用旧 DAG、只补跑未完成步骤。
	checkResumeFromInterruption(check)

	// 14. 断点 CAS：两个执行者基于同一 version 并发写不同步骤，Done 合并不丢。
	checkCheckpointCAS(check)

	return ok
}

// checkCheckpointCAS 用两个独立连接模拟两个进程抢同一 runID。
func checkCheckpointCAS(check func(string, bool, string)) {
	dsn := fmt.Sprintf("file:selftest-cas-%d?mode=memory&cache=shared&_pragma=busy_timeout(5000)",
		time.Now().UnixNano())
	s1, e1 := openSQLiteCheckpoint(dsn)
	s2, e2 := openSQLiteCheckpoint(dsn)
	if e1 != nil || e2 != nil {
		check("断点CAS并发合并", false, fmt.Sprintf("打开测试库失败: %v / %v", e1, e2))
		return
	}
	defer s1.Close()
	defer s2.Close()

	ctx := context.Background()
	steps := []Step{{ID: "a", Tool: "get_metric"}, {ID: "b", Tool: "get_metric"}}
	if err := s1.Save(ctx, &StepSnapshot{RunID: "cas", Question: "q", Steps: steps,
		Done: map[string]*StepResult{}}); err != nil {
		check("断点CAS并发合并", false, err.Error())
		return
	}
	b1, _ := s1.Load(ctx, "cas")
	b2, _ := s2.Load(ctx, "cas")
	b1.Done["a"] = &StepResult{StepID: "a", Output: "A"}
	b2.Done["b"] = &StepResult{StepID: "b", Output: "B"}

	errs := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); errs[0] = s1.Save(ctx, b1) }()
	go func() { defer wg.Done(); errs[1] = s2.Save(ctx, b2) }()
	wg.Wait()

	final, _ := s1.Load(ctx, "cas")
	mergeOK := errs[0] == nil && errs[1] == nil && final != nil &&
		final.Done["a"] != nil && final.Done["b"] != nil && final.Version == 3
	detail := "两执行者各写一步，Done 合并、version 单调递增"
	if final == nil {
		detail = fmt.Sprintf("回读为空；写错误=%v / %v", errs[0], errs[1])
	} else {
		detail = fmt.Sprintf("Done=%d version=%d 写错误=%v / %v", len(final.Done), final.Version, errs[0], errs[1])
	}
	check("断点CAS并发合并", mergeOK, detail)
}

// interruptingCP 模拟"进程在保存第 N 个断点后被 kill"：
// 前 allowSaves 次 Save 正常落盘，之后丢弃（等价于进程内存态丢失）并触发 onKill。
type interruptingCP struct {
	inner      CheckpointStore
	allowSaves int
	saves      int
	onKill     func()
	mu         sync.Mutex
}

func (c *interruptingCP) Load(ctx context.Context, runID string) (*StepSnapshot, error) {
	return c.inner.Load(ctx, runID)
}

func (c *interruptingCP) Save(ctx context.Context, s *StepSnapshot) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.saves++
	if c.saves > c.allowSaves {
		if c.onKill != nil {
			c.onKill() // 取消第一次 Run 的 ctx，模拟中断
		}
		return nil // 丢弃：这一步的结果从未真正落盘
	}
	return c.inner.Save(ctx, s)
}

// checkResumeFromInterruption 走完整 run() 两次，验证断点续跑闭环。
// 关键点：第二次的 planFn 故意漂移，若机制失效会表现出"用新 DAG 从头跑"。
func checkResumeFromInterruption(check func(string, bool, string)) {
	const runID = "resume-e2e"
	const question = "2024营收"
	inner := newMemCheckpoint()

	// 第一次 Run：plan 固化 DAG（Save#1）→ m 完成落盘（Save#2）→ g 完成后被 kill（Save#3 丢弃）
	ctx1, cancel := context.WithCancel(context.Background())
	defer cancel()
	killCP := &interruptingCP{inner: inner, allowSaves: 2, onKill: cancel}
	origSteps := []Step{
		{ID: "m", Tool: "get_metric", Args: `{"year":2024,"metric":"revenue"}`},
		{ID: "g", Tool: "growth_rate", Args: `{"current":"{{m.value}}","previous":10}`, DependsOn: []string{"m"}},
	}
	rc1 := runConfig{
		Tools: fakeTools(), CP: killCP, Usage: &usageAccum{}, Timeout: time.Second,
		planFn: func(_ context.Context, _ string) ([]Step, error) { return origSteps, nil },
		sumFn: func(ctx context.Context, _ string, _ []*StepResult) (string, error) {
			if err := ctx.Err(); err != nil {
				return "", err // 被 kill 后不再汇总 → 第一次 Run 以错误结束
			}
			return "2024 年营收 12.8 亿元", nil
		},
	}
	_, _, err1 := run(ctx1, rc1, runID, question)

	snap, snapErr := inner.Load(context.Background(), runID)
	partial := snapErr == nil && snap != nil && len(snap.Steps) == 2 &&
		snap.Question == question && snap.Done["m"] != nil && snap.Done["g"] == nil
	check("中断半途状态", err1 != nil && partial,
		fmt.Sprintf("第一次 Run 中断(err=%v)，断点固化 2 步、仅 m 落盘、g 未落盘", err1))

	if !partial {
		return
	}

	// 第二次 Run：同一 runID，planFn 故意返回完全不同的 steps（模拟 LLM 重规划漂移）
	rc2 := rc1
	rc2.CP = inner
	rc2.planFn = func(_ context.Context, _ string) ([]Step, error) {
		return []Step{{ID: "zzz", Tool: "rag_search", Args: `{"query":"漂移"}`}}, nil
	}
	planCalls := 0
	counted := rc2.planFn
	rc2.planFn = func(ctx context.Context, q string) ([]Step, error) {
		planCalls++
		return counted(ctx, q)
	}
	reply, tr2, err2 := run(context.Background(), rc2, runID, question)

	events := tr2.snapshot()
	seen := make(map[string]bool, len(events))
	for _, e := range events {
		seen[e.Name] = true
	}
	// 复用 m（checkpoint 事件）+ 补跑 g（step 事件），漂移的 zzz 不该出现
	reuseOK := planCalls == 0 && seen["m"] && seen["g"] && !seen["zzz"]
	snap2, _ := inner.Load(context.Background(), runID)
	doneOK := snap2 != nil && snap2.Done["m"] != nil && snap2.Done["g"] != nil && snap2.Done["zzz"] == nil
	check("中断续跑闭环", err2 == nil && reuseOK && doneOK && !reply.Refused,
		fmt.Sprintf("planFn 调用=%d(应为0)，复用 m/补跑 g、无漂移 zzz，拒答=%v", planCalls, reply.Refused))
}

// checkConcurrentTraces 并发 20 个 run，各自 trace 只含自己的事件。
func checkConcurrentTraces(check func(string, bool, string)) {
	const n = 20
	cfg := execConfig{Tools: fakeTools(), CP: nil, Timeout: time.Second, MaxRetry: 0}
	var wg sync.WaitGroup
	bad := 0
	var mu sync.Mutex
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("trace-%d", i)
			tr := newPlanTrace(id, nil)
			ctx := withTrace(context.Background(), tr)
			steps := []Step{{ID: "s", Tool: "calculate", Args: `{"expression":"1+1"}`}}
			executeDAG(ctx, steps, cfg, nil)
			snap := tr.snapshot()
			for _, e := range snap {
				if e.Name != "s" {
					mu.Lock()
					bad++
					mu.Unlock()
				}
			}
		}(i)
	}
	wg.Wait()
	check("trace并发隔离", bad == 0, fmt.Sprintf("%d 个并发 run，串数据事件=%d", n, bad))
}

// fakeTools 用 utils.InferTool 构造真实可调用工具（离线、零成本）。
func fakeTools() map[string]tool.InvokableTool {
	built, err := buildTools()
	if err != nil {
		panic(err)
	}
	return built
}

// errTransient 供单测验证错误分级（transient 关键词）。
var errTransient = errors.New("temporary network error")
