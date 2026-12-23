// supervisor/runtime.go — runConfig 组装与单轮 run 编排。
//
// 所有外部依赖（Host 模型 / 专家执行 / 汇总 / 路由 / 黑板 / 熔断）都可在
// runConfig 注入，默认实现用真实模型；离线自测注入桩函数，零成本覆盖全链路。
package main

import (
	"context"
	"fmt"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
)

// supRequest 一次运行的输入。
type supRequest struct {
	Question string
	RunID    string
	ReqCtx   requestContext // 权限上下文（租户 + scope）
}

// runConfig 本次运行的全部依赖与预算参数。
type runConfig struct {
	RunID    string
	Question string
	ReqCtx   requestContext

	Contracts []RouteContract
	Perms     map[string]toolPerm
	AllTools  map[string]tool.InvokableTool

	Blackboard       Blackboard
	Usage            *usageAccum
	MinConfidence    float64
	RouteRetry       int
	SpecialistTimeout time.Duration
	MaxSteps         int
	MaxTokens        int
	MaxPerExpert     int
	BreakerThreshold int
	BreakerCooldown  time.Duration
	MaxSpecialistStep int

	// 可注入函数（nil 用默认真实实现）
	Route      routeFuncForRun
	Specialist specialistFn
	Sum        sumFunc

	baseHost    model.ToolCallingChatModel
	specialists []*specialist
}

// routeFuncForRun 单轮路由函数签名（可注入）。
type routeFuncForRun = func(ctx context.Context, req supRequest) (routeDecision, error)

// specialistByName 查找注册专家。
func (rc *runConfig) specialistByName(name string) (*specialist, bool) {
	for _, s := range rc.specialists {
		if s.Name == name {
			return s, true
		}
	}
	return nil, false
}

// defaultSpecialistFn 惰性返回默认专家执行器（需真实模型与工具集）。
func (rc *runConfig) defaultSpecialistFn() specialistFn {
	return defaultSpecialistFn(rc.baseHost, rc.AllTools, rc.Perms, rc.MaxSpecialistStep)
}

// routeRequest 路由节点：可注入 Route 优先，否则用契约规则路由（离线）/模型路由。
func routeRequest(ctx context.Context, rc *runConfig, req supRequest) (routeDecision, error) {
	tr := supTraceFromCtx(ctx)
	span := tr.NewSpan(0, "route", "", "host-route")
	defer func() { tr.Add(span) }()

	var d routeDecision
	var err error
	if rc.Route != nil {
		d, err = rc.Route(ctx, req)
	} else {
		// 默认规则路由：契约可判定、无需 LLM，保证离线可跑；
		// 生产可注入 routeViaModel 包装的真实 Host 模型路由。
		d, err = ruleRoute(routeContext{Contracts: rc.Contracts, MinConfidence: rc.MinConfidence}, req.Question)
	}
	if err != nil {
		span.Status = "error"
		span.Error = err.Error()
		return routeDecision{}, err
	}
	if d.Fallback {
		span.Status = "degraded"
		span.Degraded = true
	}
	return d, nil
}

// guardCtxKey / 上下文注入。
type guardCtxKey struct{}

func withGuard(ctx context.Context, g *LoopGuard) context.Context {
	return context.WithValue(ctx, guardCtxKey{}, g)
}
func guardFromCtx(ctx context.Context) *LoopGuard {
	if g, ok := ctx.Value(guardCtxKey{}).(*LoopGuard); ok {
		return g
	}
	return nil
}

// run 执行一次完整的多 Agent 流程。
func run(ctx context.Context, rc *runConfig, runID, question string) (supervisorReply, *SupTrace, error) {
	rc.RunID = runID
	rc.Question = question
	tr := newSupTrace(runID, rc.Usage)
	ctx = withSupTrace(ctx, tr)
	ctx = withRequestContext(ctx, rc.ReqCtx)
	guard := newLoopGuard(rc.MaxSteps, rc.MaxTokens, rc.MaxPerExpert, rc.Usage)
	ctx = withGuard(ctx, guard)

	// 每个 run 重置专家熔断状态？否——熔断跨 run 才有意义（持续故障的专家应被隔离）。
	// 熔断状态挂在 specialist 上，由调用方决定生命周期；这里只确保已初始化。
	for _, s := range rc.specialists {
		if s.Breaker == nil {
			s.Breaker = newBreaker(rc.BreakerThreshold, rc.BreakerCooldown)
		}
	}

	graph, err := buildSupervisorGraph(rc)
	if err != nil {
		return supervisorReply{}, tr, err
	}
	reply, err := graph.Invoke(ctx, supRequest{Question: question, RunID: runID, ReqCtx: rc.ReqCtx})
	if err != nil {
		return supervisorReply{}, tr, err
	}
	if err := attachTraceUsage(tr); err != nil {
		return reply, tr, err
	}
	return reply, tr, nil
}

// attachTraceUsage 占位：把 usage 快照挂到 trace（usage 指针已共享，这里仅做一致性检查）。
func attachTraceUsage(tr *SupTrace) error {
	if tr == nil {
		return fmt.Errorf("trace 为空")
	}
	return nil
}
