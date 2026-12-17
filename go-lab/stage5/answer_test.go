package main

import "testing"

func TestParseAnswerRejectsMissingEvidence(t *testing.T) {
	bad := `{"conclusion":"增长","evidence":"无数字","source":"get_metric","confidence":"high"}`
	if _, err := parseAnswer(bad); err == nil {
		t.Fatal("evidence 无数字应被拒收")
	}
	good := `{"conclusion":"营收12.8亿","evidence":"12.8/10-1=28%","source":"get_metric","confidence":"high"}`
	ans, err := parseAnswer(good)
	if err != nil || ans.Conclusion != "营收12.8亿" {
		t.Fatalf("合法提交应通过: %+v err=%v", ans, err)
	}
}

func TestParseAnswerRejectsInvalidJSON(t *testing.T) {
	if _, err := parseAnswer("不是 JSON"); err == nil {
		t.Fatal("非 JSON 输出应被拒收")
	}
}
