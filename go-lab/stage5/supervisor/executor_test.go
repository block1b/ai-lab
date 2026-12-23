package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestParseExpertOutput(t *testing.T) {
	// 合法 JSON
	r := parseExpertOutput("calc", `{"answer":"12.8亿","evidence":"2024 revenue = 12.8","source":"get_metric","confidence":0.9}`)
	if r.Status != "ok" || r.Evidence == "" || r.Confidence != 0.9 {
		t.Fatalf("合法输出解析错误: %+v", r)
	}
	// ```json 包裹
	r = parseExpertOutput("calc", "```json\n{\"answer\":\"x\",\"evidence\":\"d\"}\n```")
	if r.Status != "ok" {
		t.Fatalf("包裹 JSON 应可解析: %+v", r)
	}
	// 无 evidence → partial
	r = parseExpertOutput("calc", `{"answer":"x","evidence":"","confidence":0.5}`)
	if r.Status != "partial" {
		t.Fatalf("无证据应 partial: %+v", r)
	}
	// 非 JSON → partial 保留原文
	r = parseExpertOutput("calc", "这是一段自由文本")
	if r.Status != "partial" || r.Answer != "这是一段自由文本" || r.Evidence != "" {
		t.Fatalf("非 JSON 应降级保留原文: %+v", r)
	}
}

func TestVerifyAnswer(t *testing.T) {
	ev := "2024 年 revenue = 12.8 亿元"
	if u := verifyAnswer("营收 12.8 亿元", ev); len(u) != 0 {
		t.Errorf("数字都有据，应通过: %v", u)
	}
	if u := verifyAnswer("营收 99.9 亿元", ev); len(u) == 0 || u[0] != "99.9" {
		t.Errorf("应识别无据数字 99.9: %v", u)
	}
}

func TestBuildEvidenceContext(t *testing.T) {
	results := []*expertResult{
		{Specialist: "calc", Evidence: "revenue=12.8", Source: "get_metric", Status: "ok"},
		{Specialist: "researcher", Evidence: "", Status: "partial", Answer: "无证据正文"},
		nil,
	}
	ctx, items := buildEvidenceContext(results)
	if !containsSub(ctx, "revenue=12.8") || containsSub(ctx, "无证据正文") {
		t.Errorf("只应拼 evidence，不拼无证据正文: %s", ctx)
	}
	if len(items) != 1 || items[0].Specialist != "calc" {
		t.Errorf("evidence items 错误: %+v", items)
	}
}

func TestLoopGuard(t *testing.T) {
	g := newLoopGuard(5, 0, 2, &usageAccum{})
	if !g.Check("researcher").Allowed {
		t.Fatal("初始应放行")
	}
	g.Commit("researcher", 1)
	g.Commit("researcher", 1)
	if g.Check("researcher").Allowed {
		t.Fatal("单专家超 2 次应拒绝")
	}
	if !g.Check("calculator").Allowed {
		t.Fatal("其他专家不受影响")
	}
	// 总步数上限
	g2 := newLoopGuard(2, 0, 10, &usageAccum{})
	g2.Commit("a", 1)
	g2.Commit("b", 1)
	if g2.Check("c").Allowed {
		t.Fatal("总步数达上限应拒绝")
	}
	// token 上限
	u := &usageAccum{}
	u.add(200, 200)
	g3 := newLoopGuard(100, 300, 10, u)
	if g3.Check("a").Allowed {
		t.Fatal("token 超上限应拒绝")
	}
	// Block 显式熔断
	g4 := newLoopGuard(100, 0, 10, &usageAccum{})
	g4.Block("x")
	if g4.Check("x").Allowed {
		t.Fatal("Block 后应拒绝")
	}
}

func TestDispatchDegradationAndSpans(t *testing.T) {
	rc := offlineRunConfig(newMemBlackboard())
	tr := newSupTrace("t", rc.Usage)
	ctx := withSupTrace(context.Background(), tr)
	ctx = withGuard(ctx, newLoopGuard(12, 0, 2, rc.Usage))
	decision := routeDecision{Specialists: []string{"researcher", "calculator"}, Confidence: 0.9}
	results := dispatchSpecialists(ctx, rc, decision, hostSpanID, nil)

	if len(results) != 2 {
		t.Fatalf("应返回 2 个专家结果: %d", len(results))
	}
	byName := map[string]*expertResult{}
	for _, r := range results {
		byName[r.Specialist] = r
	}
	if byName["researcher"].Status != "ok" || byName["calculator"].Status != "partial" {
		t.Fatalf("一成一败应正确标记: %+v", byName)
	}
	// 失败专家降级结果带说明，且无 evidence（不污染汇总）
	if !strings.Contains(byName["calculator"].Note, "模拟专家故障") {
		t.Errorf("降级说明应含原因: %s", byName["calculator"].Note)
	}
	// span 带 specialist 标识与 parent
	spans := tr.SpecialistSpans()
	if len(spans) != 2 {
		t.Fatalf("应有 2 个 specialist span: %d", len(spans))
	}
	for _, s := range spans {
		if s.ParentID != hostSpanID || s.Specialist == "" {
			t.Errorf("span 缺 parent/specialist 标识: %+v", s)
		}
	}
}

func TestDispatchLoopBlocked(t *testing.T) {
	rc := offlineRunConfig(newMemBlackboard())
	guard := newLoopGuard(12, 0, 1, rc.Usage)
	tr := newSupTrace("t2", rc.Usage)
	ctx := withSupTrace(context.Background(), tr)
	// 先把 researcher 派满，第二次会被循环熔断
	_ = dispatchSpecialists(ctx, rc, routeDecision{Specialists: []string{"researcher"}}, hostSpanID, guard)
	results := dispatchSpecialists(ctx, rc, routeDecision{Specialists: []string{"researcher"}}, hostSpanID, guard)
	if len(results) != 1 || results[0].Status != "loop-blocked" {
		t.Fatalf("重复派发应循环熔断: %+v", results)
	}
}

func TestSummarizeRefusal(t *testing.T) {
	rc := offlineRunConfig(newMemBlackboard())
	tr := newSupTrace("sum", rc.Usage)
	ctx := withSupTrace(context.Background(), tr)
	// 所有专家无 evidence → 拒答
	results := []*expertResult{{Specialist: "researcher", Status: "partial", Answer: "无证据"}}
	reply, err := summarize(ctx, rc, "问题", results)
	if err != nil || !reply.Refused || reply.Status != "insufficient_evidence" {
		t.Fatalf("无证据应拒答: %+v %v", reply, err)
	}
	// 答案为编造数字 → 拒答
	rc.Sum = func(_ context.Context, _, _ string, _ []*expertResult) (string, error) {
		return "营收 99 亿元", nil
	}
	results = []*expertResult{{Specialist: "calc", Evidence: "revenue=12.8", Status: "ok"}}
	reply, err = summarize(ctx, rc, "问题", results)
	if err != nil || !reply.Refused || len(reply.Unbacked) == 0 {
		t.Fatalf("编造数字应拒答: %+v %v", reply, err)
	}
	// 有据答案 + 降级专家 → partial 带说明
	rc.Sum = func(_ context.Context, _, _ string, _ []*expertResult) (string, error) {
		return "营收 12.8 亿元", nil
	}
	results = []*expertResult{
		{Specialist: "calc", Evidence: "revenue=12.8", Status: "ok"},
		{Specialist: "researcher", Status: "unavailable", Note: "timeout"},
	}
	reply, err = summarize(ctx, rc, "问题", results)
	if err != nil || reply.Refused || reply.Status != "partial" || !strings.Contains(reply.Answer, "不完整") {
		t.Fatalf("有据+降级应 partial: %+v %v", reply, err)
	}
	_ = fmt.Sprint()
}
