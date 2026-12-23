package main

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/cloudwego/eino/schema"
)

func TestContractMatch(t *testing.T) {
	r, _ := contractByName(defaultContracts, "researcher")
	c, _ := contractByName(defaultContracts, "calculator")
	cases := []struct {
		q        string
		contract RouteContract
		want     bool
	}{
		{"有哪些风险", r, true},
		{"计算增长率是多少", r, false}, // Excludes 命中
		{"2024营收是多少", c, true},
		{"增长的原因是什么", c, false}, // Excludes 命中
		{"海外收入占比", c, true},
	}
	for _, tc := range cases {
		got, _ := tc.contract.Match(tc.q)
		if got != tc.want {
			t.Errorf("Match(%q, %s) = %v, want %v", tc.q, tc.contract.Name, got, tc.want)
		}
	}
}

func TestContractDescribe(t *testing.T) {
	r, _ := contractByName(defaultContracts, "researcher")
	d := r.Describe()
	for _, kw := range []string{"接受:", "产出:", "不接受:"} {
		if !containsSub(d, kw) {
			t.Errorf("Describe 缺少 %q: %s", kw, d)
		}
	}
}

func TestParseRouteStrict(t *testing.T) {
	valid := map[string]bool{"researcher": true, "calculator": true}
	mkMsg := func(args string) *schema.Message {
		return &schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{
			{ID: "1", Type: "function", Function: schema.FunctionCall{Name: "submit_route", Arguments: args}},
		}}
	}
	// 合法
	in, err := parseRoute(mkMsg(`{"specialists":["researcher","calculator"],"reason":"两者都需","confidence":0.9}`), valid)
	if err != nil || len(in.Specialists) != 2 {
		t.Fatalf("合法路由解析失败: %v %+v", err, in)
	}
	bad := []string{
		`{"specialists":[],"reason":"x","confidence":0.9}`,       // 空
		`{"specialists":["unknown"],"reason":"x","confidence":0.9}`, // 未知专家
		`{"specialists":["researcher","researcher"],"reason":"x","confidence":0.9}`, // 重复
		`{"specialists":["researcher"],"reason":"x","confidence":1.5}`, // 越界
		`{bad json`, // 非法 JSON
	}
	for _, raw := range bad {
		if _, err := parseRoute(mkMsg(raw), valid); err == nil {
			t.Errorf("应拒绝非法路由: %s", raw)
		}
	}
	// 非 submit_route 调用
	other := &schema.Message{ToolCalls: []schema.ToolCall{
		{ID: "1", Type: "function", Function: schema.FunctionCall{Name: "other", Arguments: `{}`}},
	}}
	if _, err := parseRoute(other, valid); err == nil {
		t.Error("非 submit_route 调用应报错")
	}
	if _, err := parseRoute(nil, valid); err == nil {
		t.Error("nil 消息应报错")
	}
}

func TestDecideFallback(t *testing.T) {
	// 高置信度：全部派发
	d := decide(routeInput{Specialists: []string{"researcher", "calculator"}, Confidence: 0.9}, 0.6)
	if d.Fallback || len(d.Specialists) != 2 {
		t.Fatalf("高置信度应全派: %+v", d)
	}
	// 低置信度：只保留一个 + 标记 fallback，避免多专家误派放大
	d = decide(routeInput{Specialists: []string{"researcher", "calculator"}, Confidence: 0.3}, 0.6)
	if !d.Fallback || len(d.Specialists) != 1 {
		t.Fatalf("低置信度应兜底单专家: %+v", d)
	}
}

func TestContractEvidence(t *testing.T) {
	r, _ := contractByName(defaultContracts, "researcher")
	c, _ := contractByName(defaultContracts, "calculator")
	ev := r.Evidence("公司面临哪些风险？")
	if len(ev.Hits) != 1 || ev.Hits[0] != "风险" || ev.Coverage <= 0 || ev.Strength <= 0 {
		t.Fatalf("正常命中证据异常: %+v", ev)
	}
	longEv := r.Evidence("原文里关于客户集中度的段落")
	if len(longEv.Hits) != 3 || longEv.Specificity != 1 || longEv.Strength <= ev.Strength {
		t.Fatalf("长短语应比单词更强: %+v vs %+v", longEv, ev)
	}
	ex := c.Evidence("增长的原因是什么")
	if ex.Excluded != "原因" || ex.Strength != 0 || len(ex.Hits) != 0 {
		t.Fatalf("排除项应使强度归零: %+v", ex)
	}
	none := r.Evidence("2024 年营收是多少")
	if len(none.Hits) != 0 || none.Strength != 0 {
		t.Fatalf("未命中应强度归零: %+v", none)
	}
}

func TestRuleRouteConfidence(t *testing.T) {
	rc := routeContext{Contracts: defaultContracts, MinConfidence: 0.6}
	// 实质命中：置信度应高于阈值，不兜底
	d, err := ruleRoute(rc, "公司面临哪些风险？")
	if err != nil || d.Fallback || d.Confidence < rc.MinConfidence || !sameSet(d.Specialists, []string{"researcher"}) {
		t.Fatalf("实质命中应高置信度直派: %+v err=%v", d, err)
	}
	// 复合意图：两专家证据均充分，不兜底
	d, err = ruleRoute(rc, "营收增长和风险分别如何")
	if err != nil || d.Fallback || d.Confidence < rc.MinConfidence || !sameSet(d.Specialists, []string{"researcher", "calculator"}) {
		t.Fatalf("复合意图应全派: %+v err=%v", d, err)
	}
	// 边缘擦词：长句只蹭到一个短词，置信度必须落到阈值下并经 decide 裁成单专家
	weak := "请帮我从这份年度财报里面仔细找一找有没有关于风险方面的任何描述或者提示信息"
	d, err = ruleRoute(rc, weak)
	if err != nil || !d.Fallback || d.Confidence >= rc.MinConfidence || len(d.Specialists) != 1 {
		t.Fatalf("边缘擦词应触发低置信度兜底: %+v err=%v", d, err)
	}
	// 无命中：0 置信度兜底
	d, err = ruleRoute(rc, "今天天气怎么样")
	if err != nil || !d.Fallback || d.Confidence != 0 || len(d.Specialists) != 0 {
		t.Fatalf("无命中应空派兜底: %+v err=%v", d, err)
	}
	// 阈值确实生效：抬高阈值后，原本直派的命中也应转入兜底
	d, err = ruleRoute(routeContext{Contracts: defaultContracts, MinConfidence: 0.9}, "公司面临哪些风险？")
	if err != nil || !d.Fallback || len(d.Specialists) != 1 {
		t.Fatalf("抬高阈值应触发兜底: %+v err=%v", d, err)
	}
}

func TestRouteToolSchemaStrict(t *testing.T) {
	info, err := routeToolSchema()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	for _, kw := range []string{"submit_route", "specialists", "confidence"} {
		if !containsSub(s, kw) {
			t.Errorf("submit_route schema 缺少 %q: %s", kw, s)
		}
	}
}

func TestEvaluateRouting(t *testing.T) {
	rc := routeContext{Contracts: defaultContracts, MinConfidence: 0.6}
	rep := evaluateRouting(defaultRouteEvalSet, rc, nil)
	if rep.Total != len(defaultRouteEvalSet) || rep.Misroute != 0 {
		t.Fatalf("规则基线应 0 误派: total=%d misroute=%d", rep.Total, rep.Misroute)
	}
	// 注入一个恒错的路由函数，验证误派率计算与明细
	badFn := func(ctx routeContext, q string) (routeDecision, error) {
		return routeDecision{Specialists: []string{"nonexistent"}}, nil
	}
	badRep := evaluateRouting(defaultRouteEvalSet, rc, badFn)
	if badRep.Misroute != badRep.Total || badRep.MisrouteRate != 1.0 {
		t.Fatalf("恒错路由误派率应为 1.0: %+v", badRep)
	}
}

func TestSameSet(t *testing.T) {
	if !sameSet([]string{"a", "b"}, []string{"b", "a"}) {
		t.Error("忽略顺序应相等")
	}
	if sameSet([]string{"a", "a"}, []string{"a"}) {
		t.Error("重复元素应不等")
	}
	if sameSet([]string{"a"}, []string{"a", "b"}) {
		t.Error("长度不同应不等")
	}
	_ = fmt.Sprint()
}

func containsSub(s, sub string) bool {
	return len(s) >= len(sub) && indexOf(s, sub) >= 0
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
