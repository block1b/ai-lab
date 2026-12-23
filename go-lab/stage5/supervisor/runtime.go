// supervisor/runtime.go — runConfig 组装与单轮 run 编排。
//
// 所有外部依赖（Host 模型 / 专家执行 / 汇总 / 路由 / 背景 / 熔断）都可在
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

	Background       Background
	Usage            *usageAccum
	MinConfidence    float64
	RouteRetry       int
	SpecialistTimeout time.Duration
	MaxSteps          int
	MaxTokens         int
	MaxPerExpert      int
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
		// 生产用 modelRouteFn(meteredHost, contracts, minConfidence, retry) 包装 routeViaModel 注入 rc.Route。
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
	// 浅拷贝 runConfig：RunID/Question 是请求级字段，不回写共享 rc，
	// 保证并发 run 共享 specialists / Usage 父账本时不互相污染。
	runRC := *rc
	runRC.RunID = runID
	runRC.Question = question
	// 背景是 run 级协同状态：结束时清理，避免常驻服务按 runID 无限累积。
	if runRC.Background != nil {
		defer runRC.Background.Clear(runID)
	}
	// 单次 run 独立子账本：模型经 ctx 记账，同时汇总到 rc.Usage（进程级累计）。
	// 并发 run 互不污染，LoopGuard 的 token 预算也按本次 run 计算。
	runUsage := newChildUsage(rc.Usage)
	tr := newSupTrace(runID, runUsage)
	defer attachTraceUsage(tr) // 成功与失败路径都冻结本次增量快照
	ctx = withSupTrace(ctx, tr)
	ctx = withRequestContext(ctx, rc.ReqCtx)
	ctx = withUsage(ctx, runUsage)
	guard := newLoopGuard(rc.MaxSteps, rc.MaxTokens, rc.MaxPerExpert, runUsage)
	ctx = withGuard(ctx, guard)

	// 熔断状态挂在 specialist 上、跨 run 共享，必须在组装期初始化。
	// run() 只读校验不写回，避免并发首个 run 对共享字段产生写竞态。
	for _, s := range rc.specialists {
		if s.Breaker == nil {
			return supervisorReply{}, tr, fmt.Errorf("专家 %s 未初始化 Breaker，请在组装期调用 newBreaker", s.Name)
		}
	}

	graph, err := buildSupervisorGraph(&runRC)
	if err != nil {
		return supervisorReply{}, tr, err
	}
	reply, err := graph.Invoke(ctx, supRequest{Question: question, RunID: runID, ReqCtx: rc.ReqCtx})
	if err != nil {
		return supervisorReply{}, tr, err
	}
	return reply, tr, nil
}

// attachTraceUsage 在 run 结束时把单次 run 的 usage 增量快照冻结到 trace。
func attachTraceUsage(tr *SupTrace) {
	tr.FreezeUsage()
}
