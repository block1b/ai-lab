package main

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
)

// 离线测试用 runConfig：共享父账本 + 注入桩专家，专家通过 ctx 子账本模拟模型 token 记账。
func usageTestConfig(parent *usageAccum, add func(ctx context.Context)) *runConfig {
	specs := []*specialist{
		{Name: "researcher", Contract: mustContract(defaultContracts, "researcher"),
			Breaker: newBreaker(3, time.Second)},
	}
	specFn := func(ctx context.Context, _ *specialist, _, _ string) (*expertResult, error) {
		if add != nil {
			add(ctx)
		}
		return &expertResult{Specialist: "researcher", Answer: "12.8", Evidence: "营收 12.8 亿元",
			Source: "rag_search", Confidence: 0.9, Status: "ok"}, nil
	}
	return &runConfig{
		Contracts: defaultContracts, Blackboard: newMemBlackboard(), Usage: parent,
		MinConfidence: 0.6, RouteRetry: 0, SpecialistTimeout: time.Second,
		MaxSteps: 12, MaxPerExpert: 2, MaxSpecialistStep: 6,
		Route: func(_ context.Context, _ supRequest) (routeDecision, error) {
			return withBatches(routeDecision{Specialists: []string{"researcher"},
				Reason: "测试", Confidence: 0.9}, defaultContracts), nil
		},
		Specialist: specFn,
		Sum: func(context.Context, string, string, []*expertResult) (string, error) {
			return "12.8", nil
		},
		ReqCtx:      requestContext{Tenant: "default", Scopes: map[string]bool{}},
		specialists: specs,
	}
}

func TestRunUsageSnapshotIsPerRun(t *testing.T) {
	parent := &usageAccum{}
	parent.add(1000, 500) // 模拟此前已有 run 的进程级累计

	rc := usageTestConfig(parent, func(ctx context.Context) {
		u := usageFromCtx(ctx)
		if u == nil {
			t.Error("ctx 中缺少单次 run 子账本")
			return
		}
		u.add(10, 5)
	})

	_, tr1, err := run(context.Background(), rc, "run-1", "营收多少")
	if err != nil {
		t.Fatalf("run-1 失败: %v", err)
	}
	got1 := tr1.UsageSnapshot()
	if got1 != (usageSnapshot{Prompt: 10, Completion: 5, Calls: 1}) {
		t.Fatalf("run-1 增量快照应为本次 10/5/1，不含历史累计: %+v", got1)
	}
	if got := parent.snapshot(); got != (usageSnapshot{Prompt: 1010, Completion: 505, Calls: 2}) {
		t.Fatalf("父账本应累计历史 + run-1: %+v", got)
	}

	// 复用同一个 rc 跑第二次，模拟常驻服务共享 runConfig / specialists。
	_, tr2, err := run(context.Background(), rc, "run-2", "营收多少")
	if err != nil {
		t.Fatalf("run-2 失败: %v", err)
	}
	got2 := tr2.UsageSnapshot()
	if got2 != (usageSnapshot{Prompt: 10, Completion: 5, Calls: 1}) {
		t.Fatalf("run-2 增量快照应只含本次: %+v", got2)
	}
	if got := parent.snapshot(); got != (usageSnapshot{Prompt: 1020, Completion: 510, Calls: 3}) {
		t.Fatalf("父账本应累计两次 run: %+v", got)
	}
	if tr1.UsageSnapshot() != got1 {
		t.Fatalf("run-1 已冻结快照不应随后续 run 变化: %+v", tr1.UsageSnapshot())
	}
	if rc.RunID == "run-2" || rc.Question != "" {
		t.Fatalf("run() 不应回写共享 rc 的请求级字段: RunID=%q Question=%q", rc.RunID, rc.Question)
	}
}

func TestTraceUsageFrozenOnError(t *testing.T) {
	parent := &usageAccum{}
	rc := usageTestConfig(parent, func(ctx context.Context) {
		usageFromCtx(ctx).add(7, 3)
	})
	rc.Sum = func(context.Context, string, string, []*expertResult) (string, error) {
		return "", fmt.Errorf("模拟汇总失败")
	}
	_, tr, err := run(context.Background(), rc, "run-err", "营收多少")
	if err == nil {
		t.Fatal("预期汇总故障返回错误")
	}
	if got := tr.UsageSnapshot(); got != (usageSnapshot{Prompt: 7, Completion: 3, Calls: 1}) {
		t.Fatalf("失败路径也应冻结本次已发生的 token 增量: %+v", got)
	}
}

func TestLoopGuardUsesPerRunUsage(t *testing.T) {
	parent := &usageAccum{}
	parent.add(1000, 0) // 历史累计远超预算，但不应影响新 run
	child := newChildUsage(parent)
	g := newLoopGuard(12, 100, 2, child)
	if v := g.Check("researcher"); !v.Allowed {
		t.Fatalf("新 run 预算应按增量计，历史累计不应触发拦截: %+v", v)
	}
	child.add(60, 50)
	if v := g.Check("researcher"); v.Allowed {
		t.Fatal("本次 run 增量超预算时应拦截")
	}
}

func TestMeteredModelBillsCtxUsage(t *testing.T) {
	resp := &schema.Message{
		Role: schema.Assistant, Content: "ok",
		ResponseMeta: &schema.ResponseMeta{Usage: &schema.TokenUsage{PromptTokens: 11, CompletionTokens: 4}},
	}
	stub := &stubRouteModel{responses: []*schema.Message{resp, resp}}
	fallback := &usageAccum{}
	m := &meteredModel{ToolCallingChatModel: stub, usage: fallback}

	parent := &usageAccum{}
	child := newChildUsage(parent)
	ctx := withUsage(context.Background(), child)
	if _, err := m.Generate(ctx, nil); err != nil {
		t.Fatalf("Generate 失败: %v", err)
	}
	if got := child.snapshot(); got != (usageSnapshot{Prompt: 11, Completion: 4, Calls: 1}) {
		t.Fatalf("应记入 ctx 子账本: %+v", got)
	}
	if got := parent.snapshot(); got != (usageSnapshot{Prompt: 11, Completion: 4, Calls: 1}) {
		t.Fatalf("应同步汇总到父账本: %+v", got)
	}
	if got := fallback.snapshot(); got.Calls != 0 {
		t.Fatalf("有 ctx 账本时不应重复记入 fallback: %+v", got)
	}

	// 无 ctx 子账本时退回构造期注入的 usage。
	if _, err := m.Generate(context.Background(), nil); err != nil {
		t.Fatalf("Generate 失败: %v", err)
	}
	if got := fallback.snapshot(); got != (usageSnapshot{Prompt: 11, Completion: 4, Calls: 1}) {
		t.Fatalf("无 ctx 账本时应记入 fallback: %+v", got)
	}
}
