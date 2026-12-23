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

	// 3. 低置信度兜底可达：规则路由置信度由证据强度算出，边缘擦词应压到阈值下。
	rcRoute := routeContext{Contracts: defaultContracts, MinConfidence: 0.6}
	weak, _ := ruleRoute(rcRoute, "请帮我从这份年度财报里面仔细找一找有没有关于风险方面的任何描述或者提示信息")
	strong, _ := ruleRoute(rcRoute, "公司面临哪些风险？")
	check("低置信度兜底可达", weak.Fallback && !strong.Fallback && weak.Confidence < 0.6 && strong.Confidence >= 0.6,
		fmt.Sprintf("边缘擦词 %.2f→fallback / 实质命中 %.2f→直派", weak.Confidence, strong.Confidence))

	// 4. 熔断状态机：连续失败到阈值打开，冷却后 half-open 放行一次。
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

	// 5. 背景按 runID 隔离 + artifact 复用。
	bb := newMemBackground()
	_ = bb.Write("r1", "k", "v", "researcher")
	_, hit1 := bb.Read("r1", "k")
	_, hit2 := bb.Read("r2", "k")
	check("背景 runID 隔离", hit1 && !hit2, "同 key 跨 run 不串")

	// 6. 单专家失败降级为部分答案，不拖垮整体 + span 带 specialist 标识。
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

	// 7. 并发 run trace 不串。
	check("并发 trace 隔离", concurrentTraceIsolated(), "20 个并发 run 各自独立 span")

	// 8. 分批派发 + 背景稳定交接：后一批必读到前一批写入的 evidence。
	brc, backgroundSeen := batchRunConfig()
	breply, btr, berr := run(context.Background(), brc, "sel-batch", "分析营收增长和风险")
	if berr == nil && *backgroundSeen && len(breply.Evidence) == 2 {
		spans := btr.SpecialistSpans()
		ordered := len(spans) == 2 && spans[0].Batch == 1 && spans[1].Batch == 2 &&
			spans[0].Specialist == "researcher" && spans[1].Specialist == "calculator" &&
			spans[0].BackgroundBytes == 0 && spans[1].BackgroundBytes > 0 &&
			sameSet(spans[1].BackgroundKeys, []string{"text.findings"})
		check("分批派发与背景交接", ordered,
			"2 批串行，calculator 按契约复用 text.findings，span.BackgroundKeys 可查，Batch=1→2")
	} else {
		check("分批派发与背景交接", false, fmt.Sprintf("backgroundSeen=%v evidence=%d err=%v", *backgroundSeen, len(breply.Evidence), berr))
	}

	return ok
}

// batchRunConfig 构造有显式依赖的离线 runConfig：calculator 依赖 researcher。
// 返回的 backgroundSeen 标记后一批是否稳定读到前一批写入背景的 evidence。
func batchRunConfig() (*runConfig, *bool) {
	contracts := []RouteContract{
		{Name: "researcher", Inputs: []string{"风险", "营收", "分析"},
			Outputs: []string{"text.findings"}, Use: "检索财报原文"},
		{Name: "calculator", Inputs: []string{"营收", "分析"},
			Outputs: []string{"numeric.metric"}, DependsOn: []string{"researcher"},
			Use: "基于检索发现做数值计算"},
	}
	specs := []*specialist{
		{Name: "researcher", Contract: contracts[0], Breaker: newBreaker(3, time.Second)},
		{Name: "calculator", Contract: contracts[1], Breaker: newBreaker(3, time.Second)},
	}
	backgroundSeen := new(bool)
	specFn := func(ctx context.Context, s *specialist, question, background string) (*expertResult, error) {
		if s.Name == "researcher" {
			return &expertResult{Specialist: s.Name, Answer: "2024 年营收 12.8 亿元",
				Evidence: "2024 年营收 12.8 亿元", Source: "rag_search",
				Confidence: 0.9, Status: "ok"}, nil
		}
		*backgroundSeen = strings.Contains(background, "[researcher] text.findings") &&
			strings.Contains(background, "12.8")
		if !*backgroundSeen {
			return &expertResult{Specialist: s.Name, Answer: "缺少上游检索依据",
				Evidence: "", Source: "calculate", Confidence: 0, Status: "partial",
				Note: "未读到依赖的 text.findings"}, nil
		}
		return &expertResult{Specialist: s.Name, Answer: "基于检索结果计算增长",
			Evidence: "基于上游 text.findings 的营收 12.8 亿元，同比增长 8%", Source: "calculate",
			Confidence: 0.9, Status: "ok"}, nil
	}
	rc := &runConfig{
		Contracts: contracts, Background: newMemBackground(), Usage: &usageAccum{},
		MinConfidence: 0.6, RouteRetry: 0, SpecialistTimeout: 2 * time.Second,
		MaxSteps: 12, MaxPerExpert: 2, MaxSpecialistStep: 6, Specialist: specFn,
		ReqCtx: requestContext{Tenant: "default", Scopes: map[string]bool{}},
		specialists: specs,
	}
	rc.Route = func(ctx context.Context, req supRequest) (routeDecision, error) {
		return withBatches(routeDecision{Specialists: []string{"researcher", "calculator"},
			Reason: "复合意图", Confidence: 0.9}, contracts), nil
	}
	return rc, backgroundSeen
}

// offlineRunConfig 用注入桩构造离线 runConfig：一个专家失败，一个成功。
func offlineRunConfig(bb Background) *runConfig {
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
	specFn := func(ctx context.Context, s *specialist, question, background string) (*expertResult, error) {
		if s.Name == "calculator" {
			return nil, fmt.Errorf("模拟专家故障") // 失败降级
		}
		return &expertResult{Specialist: s.Name, Answer: "供应链与汇率风险", Evidence: "供应链成本波动风险",
			Source: "rag_search", Confidence: 0.8, Status: "ok"}, nil
	}
	return &runConfig{
		Contracts: defaultContracts, Perms: defaultToolPerms, AllTools: nil,
		Background: bb, Usage: usage, MinConfidence: 0.6, RouteRetry: 0,
		SpecialistTimeout: 2 * time.Second, MaxSteps: 12, MaxPerExpert: 2,
		MaxSpecialistStep: 6,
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
			rc := offlineRunConfig(newMemBackground())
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
