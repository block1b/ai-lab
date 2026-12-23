// supervisor/executor.go — 专家并发执行：超时 + 熔断 + 降级 + 背景读写。
//
// 每个被派专家一个 goroutine，失败隔离：单个专家报错/超时/熔断不会拖垮整体，
// 降级为带说明的 partial/unavailable 结果。上游专家产出发布为背景，供下层有依赖的专家复用。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/flow/agent/react"
	"github.com/cloudwego/eino/schema"
)

// specialist 一个专家的静态配置。
type specialist struct {
	Name         string
	Contract     RouteContract
	Persona      string
	AllowedTools []string
	Breaker      *Breaker
}

// specialistFn 可注入的专家执行函数。nil 时用默认的 react.Agent 实现。
// 注入它是为了离线自测不必调真实 LLM。
type specialistFn func(ctx context.Context, s *specialist, question, background string) (*expertResult, error)

// parseExpertOutput 解析专家最终输出的结构化 JSON。
// 解析失败降级为 partial：保留原文作 answer，evidence 留空（Host 不会因为无证据而编造）。
func parseExpertOutput(name, raw string) *expertResult {
	var out expertResult
	clean := strings.TrimSpace(raw)
	// 容忍模型用 ```json ... ``` 包裹。
	clean = strings.TrimPrefix(clean, "```json")
	clean = strings.TrimPrefix(clean, "```")
	clean = strings.TrimSuffix(clean, "```")
	clean = strings.TrimSpace(clean)
	if err := json.Unmarshal([]byte(clean), &out); err != nil {
		return &expertResult{Specialist: name, Answer: raw, Status: "partial",
			Confidence: 0, Note: "专家输出非结构化 JSON，仅保留原文"}
	}
	if out.Specialist == "" {
		out.Specialist = name
	}
	if strings.TrimSpace(out.Evidence) == "" {
		out.Status = "partial"
		out.Note = "专家未给出 evidence，Host 不据此下结论"
	}
	if out.Status == "" {
		out.Status = "ok"
	}
	return &out
}

// defaultSpecialistFn 用 react.Agent 执行一次专家任务，按请求权限动态构造工具子集。
func defaultSpecialistFn(base model.ToolCallingChatModel, all map[string]tool.InvokableTool,
	perms map[string]toolPerm, maxStep int) specialistFn {
	return func(ctx context.Context, s *specialist, question, background string) (*expertResult, error) {
		rc := requestContextFromCtx(ctx)
		subset, _ := buildSpecialistTools(all, perms, s.AllowedTools, rc)
		if len(subset) == 0 {
			return nil, fmt.Errorf("专家 %s 无可用授权工具", s.Name)
		}
		tcm, ok := base.(model.ToolCallingChatModel)
		if !ok {
			return nil, fmt.Errorf("专家模型不支持 ToolCalling")
		}
		infos := make([]*schema.ToolInfo, 0, len(subset))
		baseTools := make([]tool.BaseTool, 0, len(subset))
		for _, t := range subset {
			info, err := t.Info(ctx)
			if err != nil {
				return nil, err
			}
			infos = append(infos, info)
			baseTools = append(baseTools, t)
		}
		bound, err := tcm.WithTools(infos)
		if err != nil {
			return nil, err
		}
		if maxStep <= 0 {
			maxStep = 6
		}
		ag, err := react.NewAgent(ctx, &react.AgentConfig{
			ToolCallingModel: bound,
			ToolsConfig:      compose.ToolsNodeConfig{Tools: baseTools},
			MessageModifier:  react.NewPersonaModifier(s.Persona),
			MaxStep:          maxStep,
		})
		if err != nil {
			return nil, err
		}
		msgs := []*schema.Message{schema.UserMessage(question)}
		if background != "" {
			msgs = append(msgs, schema.SystemMessage("背景（依赖的上游专家产出，可复用避免重复检索）：\n"+background))
		}
		resp, err := ag.Generate(ctx, msgs)
		if err != nil {
			return nil, err
		}
		return parseExpertOutput(s.Name, resp.Content), nil
	}
}

// dispatchSpecialists 按 decision.Batches 顺序派发：批内并发、批间串行。
// 批间串行保证前一批写入背景的 evidence 对后一批稳定可见（不靠时序竞态）。
// Batches 为空时回退为单批并发，兼容未声明依赖的路由决策。
func dispatchSpecialists(ctx context.Context, rc *runConfig, decision routeDecision,
	hostSpan int, guard *LoopGuard) []*expertResult {
	batches := decision.Batches
	if len(batches) == 0 {
		batches = [][]string{decision.Specialists}
	}
	var out []*expertResult
	for i, batch := range batches {
		if len(batch) == 0 {
			continue
		}
		out = append(out, dispatchBatch(ctx, rc, batch, i+1, hostSpan, guard)...)
	}
	return out
}

// dispatchBatch 并发派发同一批专家，返回顺序按 names 声明稳定。
func dispatchBatch(ctx context.Context, rc *runConfig, names []string, batch,
	hostSpan int, guard *LoopGuard) []*expertResult {
	results := make([]*expertResult, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		idx, expName := i, name
		sp, ok := rc.specialistByName(expName)
		if !ok {
			results[idx] = degradedResult(expName, "未注册的专家")
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[idx] = runOneSpecialist(ctx, rc, sp, batch, hostSpan, guard)
		}()
	}
	wg.Wait()
	return results
}

// runOneSpecialist 单个专家的完整执行：护栏 → 熔断 → 超时调用 → 记账 → 背景 → span。
func runOneSpecialist(ctx context.Context, rc *runConfig, sp *specialist, batch,
	hostSpan int, guard *LoopGuard) *expertResult {
	tr := supTraceFromCtx(ctx)
	span := tr.NewSpan(hostSpan, "specialist", sp.Name, "dispatch")
	span.Batch = batch
	started := time.Now()
	defer func() {
		span.Duration = time.Since(started)
		tr.Add(span)
	}()

	// 1. 循环/预算护栏：被熔断直接短路，不消耗工具调用。
	if v := guard.Check(sp.Name); !v.Allowed {
		span.Status = "blocked"
		span.Error = v.Reason
		guard.Block(sp.Name)
		res := degradedResult(sp.Name, v.Reason)
		res.Status = "loop-blocked"
		res.Note = v.Reason
		return res
	}
	guard.Commit(sp.Name, 1)

	// 2. 熔断门禁：open 冷却中或 half-open 已有在途探测时直接降级，不调专家。
	if !sp.Breaker.Allow() {
		reason := "熔断拒绝（状态 " + sp.Breaker.String() + "），冷却期内或探测进行中暂停调用"
		span.Status = "degraded"
		span.Error = "breaker rejected (" + sp.Breaker.String() + ")"
		span.Degraded = true
		return degradedResult(sp.Name, reason)
	}

	// 3. 并发超时：单专家卡住不拖垮整体；panic 转成 error 走同一记账路径，
	// 保证 half-open 探测位一定被 Record 释放，不会永久卡死。
	callCtx, cancel := context.WithTimeout(ctx, rc.SpecialistTimeout)
	defer cancel()
	allowed := upstreamArtifactKeys(sp, rc.specialists, rc.Contracts)
	background, backgroundKeys, backgroundBytes := backgroundContext(rc.Background, rc.RunID, allowed)
	span.BackgroundKeys = backgroundKeys
	span.BackgroundBytes = backgroundBytes
	fn := rc.Specialist
	if fn == nil {
		fn = rc.defaultSpecialistFn()
	}
	res, err := callSpecialistSafe(fn, callCtx, sp, rc.Question, background)
	if err != nil {
		sp.Breaker.Record(err)
		span.Status = "error"
		span.Error = err.Error()
		degraded := degradedResult(sp.Name, err.Error())
		degraded.Status = "partial"
		return degraded
	}
	sp.Breaker.Record(nil)
	span.Status = res.Status
	if res.Status == "partial" {
		span.Degraded = true
	}

	// 4. 发布背景：按契约 Outputs 发布 evidence，供有依赖的下层专家注入 SystemMessage。
	writeSpecialistArtifacts(rc.Background, rc.RunID, sp, res.Evidence)
	return res
}

// callSpecialistSafe 把专家实现里的 panic 转成 error，避免派发 goroutine 崩溃，
// 并确保上层 Record 一定被调用以释放 half-open 探测位。
func callSpecialistSafe(fn specialistFn, ctx context.Context, s *specialist,
	question, background string) (res *expertResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			res, err = nil, fmt.Errorf("专家 %s panic: %v", s.Name, r)
		}
	}()
	return fn(ctx, s, question, background)
}

// requestCtxKey 把权限上下文塞进 ctx，避免改 specialistFn 签名。
type requestCtxKey struct{}

func withRequestContext(ctx context.Context, rc requestContext) context.Context {
	return context.WithValue(ctx, requestCtxKey{}, rc)
}

func requestContextFromCtx(ctx context.Context) requestContext {
	if rc, ok := ctx.Value(requestCtxKey{}).(requestContext); ok {
		return rc
	}
	return requestContext{Scopes: map[string]bool{}}
}
