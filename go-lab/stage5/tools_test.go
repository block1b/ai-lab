package main

import (
	"context"
	"strings"
	"testing"
)

func TestBuildToolsAndCalculator(t *testing.T) {
	all, err := buildTools()
	if err != nil || len(all) != 4 {
		t.Fatalf("应构建 4 个工具: n=%d err=%v", len(all), err)
	}
	ctx := context.Background()
	got, err := calc(ctx, &calcInput{Expression: "(12.8-10)/10*100"})
	if err != nil || !strings.Contains(got, "28") {
		t.Fatalf("计算增长率: got=%q err=%v", got, err)
	}
	if _, err := calc(ctx, &calcInput{Expression: "1; rm -rf /"}); err == nil {
		t.Fatal("非法字符应被拒绝")
	}
}

func TestMetricValidation(t *testing.T) {
	if _, err := metric(context.Background(), &metricInput{Year: 2025, Metric: "revenue"}); err == nil {
		t.Fatal("非法年份应被拒绝")
	}
	got, err := metric(context.Background(), &metricInput{Year: 2024, Metric: "revenue"})
	if err != nil || !strings.Contains(got, "12.8") {
		t.Fatalf("查询指标: got=%q err=%v", got, err)
	}
}
