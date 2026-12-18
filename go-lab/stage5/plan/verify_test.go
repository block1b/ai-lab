package main

import (
	"strings"
	"testing"
)

func TestVerifyFacts(t *testing.T) {
	results := []*StepResult{
		{StepID: "s1", Output: "2024 年营收 12.8 亿元"},
		{StepID: "s2", Output: "增长率 28%"},
	}
	cases := []struct {
		name     string
		answer   string
		unbacked []string
	}{
		{"全部有据", "2024 年营收 12.8 亿元，增长 28%", nil},
		{"含编造数字", "营收 12.8 亿元，净利润 99.5 亿元", []string{"99.5"}},
		{"多数字", "营收 12.8 亿，增长 28%，另 7 亿", []string{"7"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := verifyFacts(c.answer, results)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(c.unbacked) {
				t.Fatalf("unbacked=%v want=%v", got, c.unbacked)
			}
			for i := range got {
				if got[i] != c.unbacked[i] {
					t.Fatalf("unbacked=%v want=%v", got, c.unbacked)
				}
			}
		})
	}
}

func TestVerifyFactsSkipsFailedSteps(t *testing.T) {
	results := []*StepResult{
		{StepID: "s1", Output: "只有成功结果 12.8"},
		{StepID: "s2", Error: "失败", Output: "99"}, // 失败步骤的数字不可作依据
	}
	got, _ := verifyFacts("营收 99 亿元", results)
	if len(got) != 1 || got[0] != "99" {
		t.Fatalf("失败步骤数字不应算依据: %v", got)
	}
}

func TestVerifyFactsEmptyAnswer(t *testing.T) {
	if _, err := verifyFacts("  ", nil); err == nil {
		t.Fatal("空答案应报错")
	}
}

func TestBuildSummaryContextMarksFailures(t *testing.T) {
	results := []*StepResult{
		{StepID: "s1", Output: "营收 12.8 亿元"},
		{StepID: "s2", Error: "工具超时", Tool: "get_metric"},
		{StepID: "s3", Skipped: true, Error: "依赖失败"},
	}
	ctx := buildSummaryContext("营收多少", results)
	for _, want := range []string{"营收多少", "12.8", "【失败】", "【已跳过】", "禁止编造"} {
		if !strings.Contains(ctx, want) {
			t.Fatalf("汇总上下文缺少 %q: %s", want, ctx)
		}
	}
}
