// supervisor/selftest.go — 离线自测，零成本，覆盖生产能力的全链路。
package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// supervisorSelfTest 离线自测，返回是否全部通过。
func supervisorSelfTest() bool {
	ok := true
	check := func(name string, pass bool, detail string) {
		status := "OK"
		if !pass {
			status = "FAIL"
			ok = false
		}
		fmt.Printf("  [%s] %s — %s\n", status, name, detail)
	}
	fmt.Println("=== 阶段5 Supervisor 生产实现自测（离线，零成本）===")

	// 1. 路由评测集：规则基线误派率应为 0。
	rep := evaluateRouting(defaultRouteEvalSet,
		routeContext{Contracts: defaultContracts, MinConfidence: 0.6}, nil)
	check("路由评测集", rep.Misroute == 0,
		fmt.Sprintf("%d 条，误派 %d，误派率 %.0f%%", rep.Total, rep.Misroute, rep.MisrouteRate*100))

	// 2. 契约可判定性：跨类词不误命中。
	rContract, _ := contractByName(defaultContracts, "researcher")
	cContract, _ := contractByName(defaultContracts, "calculator")
	mText, _ := rContract.Match("计算增长率是多少")
	mNum, _ := cContract.Match("风险与战略展望")
	check("契约排除边界", !mText && !mNum, "researcher 排除数值词 / calculator 排除文本词")

	// 3. 熔断状态机：连续失败到阈值打开，冷却后 half-open 放行一次。
	b := newBreaker(2, 20*time.Millisecond)
	clock := time.Now()
	b.now = func() time.Time { return clock }
	b.Record(fmt.Errorf("err"))
	b.Record(fmt.Errorf("err"))
	opened := b.State() == breakerOpen && !b.Allow()
	clock = clock.Add(50 * time.Millisecond)
	half := b.Allow() && b.State() == breakerHalfOpen
	b.Record(nil)
	b.Record(nil)
	closed := b.State() == breakerClosed
	check("熔断状态机", opened && half && closed, "closed→open→half-open→closed 全链路")

	// 4. 黑板按 runID 隔离 + artifact 复用。
	bb := newMemBlackboard()
	_ = bb.Write("r1", "k", "v", "researcher")
	_, hit1 := bb.Read("r1", "k")
	_, hit2 := bb.Read("r2", "k")
	check("黑板 runID 隔离", hit1 && !hit2, "同 key 跨 run 不串")

	// 5. 单专家失败降级为部分答案，不拖垮整体 + span 带 specialist 标识。
	rc := offlineRunConfig(bb)
	reply, tr, err := run(context.Background(), rc, "sel-fail", "营收多少和风险")
	if err == nil && reply.Status != "" {
		spans := tr.SpecialistSpans()
		ids := map[string]bool{}
		for _, s := range spans {
			ids[s.Specialist] = true
		}
		check("专家失败降级", strings.Contains(reply.Answer, "数据不足") || len(reply.Degraded) > 0 || reply.Status == "partial" || reply.Status == "insufficient_evidence",
			fmt.Sprintf("status=%s degraded=%v", reply.Status, reply.Degraded))
		check("span specialist 标识", len(spans) >= 1 && ids["calculator"] && ids["researcher"],
			fmt.Sprintf("%d 个 specialist span", len(spans)))
	} else {
		check("专家失败降级", false, "run 失败: "+fmt.Sprint(err))
		check("span specialist 标识", false, "run 失败")
	}

	// 6. 并发 run trace 不串。
	check("并发 trace 隔离", concurrentTraceIsolated(), "20 个并发 run 各自独立 span")

	return ok
}

// offlineRunConfig 用注入桩构造离线 runConfig：一个专家失败，一个成功。
func offlineRunConfig(bb Blackboard) *runConfig {
	usage := &usageAccum{}
	specs := []*specialist{
		{Name: "researcher", Contract: mustContract(defaultContracts, "researcher"),
			AllowedTools: []string{"rag_search"}, Breaker: newBreaker(3, time.Second)},
		{Name: "calculator", Contract: mustContract(defaultContracts, "calculator"),
			AllowedTools: []string{"get_metric"}, Breaker: newBreaker(3, time.Second)},
	}
	routeFn := func(ctx context.Context, req supRequest) (routeDecision, error) {
		return ruleRoute(routeContext{Contracts: defaultContracts, MinConfidence: 0.6}, req.Question)
	}
	specFn := func(ctx context.Context, s *specialist, question, board string) (*expertResult, error) {
		if s.Name == "calculator" {
			return nil, fmt.Errorf("模拟专家故障") // 失败降级
		}
		return &expertResult{Specialist: s.Name, Answer: "供应链与汇率风险", Evidence: "供应链成本波动风险",
			Source: "rag_search", Confidence: 0.8, Status: "ok"}, nil
	}
	return &runConfig{
		Contracts: defaultContracts, Perms: defaultToolPerms, AllTools: nil,
		Blackboard: bb, Usage: usage, MinConfidence: 0.6, RouteRetry: 0,
		SpecialistTimeout: 2 * time.Second, MaxSteps: 12, MaxPerExpert: 2,
		BreakerThreshold: 3, BreakerCooldown: time.Second, MaxSpecialistStep: 6,
		Route: routeFn, Specialist: specFn,
		ReqCtx: requestContext{Tenant: "default", Scopes: map[string]bool{}},
		specialists: specs,
	}
}

// concurrentTraceIsolated 并发跑多个 run，验证 trace 的 RunID 与 span 数互不串。
func concurrentTraceIsolated() bool {
	var wg sync.WaitGroup
	results := make([]bool, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rc := offlineRunConfig(newMemBlackboard())
			runID := fmt.Sprintf("conc-%d", idx)
			_, tr, err := run(context.Background(), rc, runID, "营收多少")
			if err != nil {
				results[idx] = false
				return
			}
			// 每个 trace 的 RunID 必须是自己的，span 数固定（1 route + 1 specialist + 1 summarize）。
			results[idx] = tr.RunID == runID && len(tr.Snapshot()) == 3
		}(i)
	}
	wg.Wait()
	for _, r := range results {
		if !r {
			return false
		}
	}
	return true
}
