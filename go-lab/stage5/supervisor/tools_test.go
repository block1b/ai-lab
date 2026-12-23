package main

import (
	"context"
	"testing"
)

func TestAuthorized(t *testing.T) {
	full := requestContext{Tenant: "acme", Scopes: map[string]bool{"finance:read": true, "corpus:read": true}}
	cases := []struct {
		name string
		perm toolPerm
		rc   requestContext
		want bool
	}{
		{"public", toolPerm{}, requestContext{}, true},
		{"need-scope-hit", toolPerm{Scopes: []string{"finance:read"}}, full, true},
		{"need-scope-miss", toolPerm{Scopes: []string{"finance:read"}}, requestContext{}, false},
		{"tenant-hit", toolPerm{Tenants: []string{"acme"}}, full, true},
		{"tenant-miss", toolPerm{Tenants: []string{"acme"}}, requestContext{Tenant: "other"}, false},
		{"both-miss-scope", toolPerm{Tenants: []string{"acme"}, Scopes: []string{"secret"}}, full, false},
	}
	for _, tc := range cases {
		got := authorized(tc.name, tc.perm, tc.rc)
		if got != tc.want {
			t.Errorf("authorized(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestBuildSpecialistTools(t *testing.T) {
	all, err := buildTools()
	if err != nil {
		t.Fatal(err)
	}
	rc := requestContext{Tenant: "acme", Scopes: map[string]bool{"finance:read": true}}
	// calculator 白名单 3 个，但 corpus:read 未授予 → rag_search 不在白名单本就不选；
	// get_metric 需要 finance:read 已授予 → 应拿到 3 个数值工具。
	subset, denied := buildSpecialistTools(all, defaultToolPerms,
		[]string{"calculate", "growth_rate", "get_metric"}, rc)
	if len(subset) != 3 || len(denied) != 0 {
		t.Fatalf("授权工具集错误: got=%d denied=%v", len(subset), denied)
	}
	// 去掉 finance:read → get_metric 被拒，剩 2 个
	rc2 := requestContext{Tenant: "acme", Scopes: map[string]bool{}}
	subset2, denied2 := buildSpecialistTools(all, defaultToolPerms,
		[]string{"calculate", "growth_rate", "get_metric"}, rc2)
	if len(subset2) != 2 || len(denied2) != 1 || denied2[0] != "get_metric" {
		t.Fatalf("越权裁剪失败: got=%d denied=%v", len(subset2), denied2)
	}
	// 白名单外的工具即使有权限也不给
	subset3, _ := buildSpecialistTools(all, defaultToolPerms, []string{"rag_search"},
		requestContext{Scopes: map[string]bool{"corpus:read": true}})
	if len(subset3) != 1 {
		t.Fatalf("白名单外的工具不应注入: %d", len(subset3))
	}
}

func TestToolFunctions(t *testing.T) {
	ctx := context.Background()
	if _, err := calc(ctx, &calcInput{Expression: "12.8*2"}); err != nil {
		t.Errorf("calc 失败: %v", err)
	}
	if _, err := calc(ctx, &calcInput{Expression: "1;drop"}); err == nil {
		t.Error("非法字符应拒绝")
	}
	if _, err := growth(ctx, &growthInput{Current: 12.8, Previous: 0}); err == nil {
		t.Error("previous=0 应拒绝")
	}
	if out, err := metric(ctx, &metricInput{Year: 2024, Metric: "revenue"}); err != nil || !containsSub(out, "12.8") {
		t.Errorf("metric 失败: %s %v", out, err)
	}
	if out, err := search(ctx, &searchInput{Query: "风险"}); err != nil || !containsSub(out, "风险") {
		t.Errorf("search 失败: %s %v", out, err)
	}
}
