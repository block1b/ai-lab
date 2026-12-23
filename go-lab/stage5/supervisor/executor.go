// supervisor/executor.go — 专家并发执行：超时 + 熔断 + 降级 + 黑板读写。
//
// 每个被派专家一个 goroutine，失败隔离：单个专家报错/超时/熔断不会拖垮整体，
// 降级为带说明的 partial/unavailable 结果。专家产出写黑板供后续专家复用。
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
type specialistFn func(ctx context.Context, s *specialist, question, board string) (*expertResult, error)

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
	return func(ctx context.Context, s *specialist, question, board string) (*expertResult, error) {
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
		if board != "" {
			msgs = append(msgs, schema.SystemMessage("共享黑板（其他专家已产出，可复用避免重复检索）：\n"+board))
		}
		resp, err := ag.Generate(ctx, msgs)
		if err != nil {
			return nil, err
		}
		return parseExpertOutput(s.Name, resp.Content), nil
	}
}

// dispatchSpecialists 并发派发所有选中专家，返回结构化结果（顺序按 specialists 稳定）。
func dispatchSpecialists(ctx context.Context, rc *runConfig, decision routeDecision,
	hostSpan int, guard *LoopGuard) []*expertResult {
	results := make([]*expertResult, len(decision.Specialists))
	var wg sync.WaitGroup
	for i, name := range decision.Specialists {
		idx, expName := i, name
		sp, ok := rc.specialistByName(expName)
		if !ok {
			results[idx] = degradedResult(expName, "未注册的专家")
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[idx] = runOneSpecialist(ctx, rc, sp, hostSpan, guard)
		}()
	}
	wg.Wait()
	return results
}

// runOneSpecialist 单个专家的完整执行：护栏 → 熔断 → 超时调用 → 记账 → 黑板 → span。
func runOneSpecialist(ctx context.Context, rc *runConfig, sp *specialist,
	hostSpan int, guard *LoopGuard) *expertResult {
	tr := supTraceFromCtx(ctx)
	span := tr.NewSpan(hostSpan, "specialist", sp.Name, "dispatch")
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

	// 2. 熔断状态：open 直接降级，不调专家。
	if !sp.Breaker.Allow() {
		span.Status = "degraded"
		span.Error = "breaker open"
		span.Degraded = true
		return degradedResult(sp.Name, "熔断器打开（"+sp.Breaker.String()+"），冷却期内暂停调用")
	}

	// 3. 并发超时：单专家卡住不拖垮整体。
	callCtx, cancel := context.WithTimeout(ctx, rc.SpecialistTimeout)
	defer cancel()
	board := boardContext(rc.Blackboard, rc.RunID)
	fn := rc.Specialist
	if fn == nil {
		fn = rc.defaultSpecialistFn()
	}
	res, err := fn(callCtx, sp, rc.Question, board)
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

	// 4. 写黑板：有 evidence 的产出供后续专家复用。
	if res.Evidence != "" {
		_ = rc.Blackboard.Write(rc.RunID, sp.Name+".finding", res.Evidence, sp.Name)
	}
	return res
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
