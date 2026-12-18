package main

import (
	"reflect"
	"testing"
)

func TestValidateDAG(t *testing.T) {
	cases := []struct {
		name    string
		steps   []Step
		wantErr bool
	}{
		{"空计划", nil, true},
		{"重复ID", []Step{{ID: "a", Tool: "get_metric"}, {ID: "a", Tool: "rag_search"}}, true},
		{"未知工具", []Step{{ID: "a", Tool: "hack"}}, true},
		{"悬空依赖", []Step{{ID: "a", Tool: "get_metric", DependsOn: []string{"ghost"}}}, true},
		{"自依赖", []Step{{ID: "a", Tool: "get_metric", DependsOn: []string{"a"}}}, true},
		{"环", []Step{{ID: "a", Tool: "get_metric", DependsOn: []string{"b"}},
			{ID: "b", Tool: "get_metric", DependsOn: []string{"a"}}}, true},
		{"合法", []Step{{ID: "a", Tool: "get_metric"},
			{ID: "b", Tool: "growth_rate", DependsOn: []string{"a"}}}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validateDAG(c.steps)
			if (err != nil) != c.wantErr {
				t.Fatalf("validateDAG() err=%v wantErr=%v", err, c.wantErr)
			}
		})
	}
}

func TestTopoLayers(t *testing.T) {
	steps := []Step{
		{ID: "s3", Tool: "rag_search"},
		{ID: "s2", Tool: "growth_rate", DependsOn: []string{"s1"}},
		{ID: "s1", Tool: "get_metric"},
		{ID: "s4", Tool: "calculate", DependsOn: []string{"s2", "s3"}},
	}
	layers, err := topoLayers(steps)
	if err != nil {
		t.Fatal(err)
	}
	if len(layers) != 3 {
		t.Fatalf("want 3 layers, got %d: %v", len(layers), layers)
	}
	// 同层按 ID 排序
	got0 := []string{layers[0][0].ID, layers[0][1].ID}
	if !reflect.DeepEqual(got0, []string{"s1", "s3"}) {
		t.Fatalf("layer0 order=%v", got0)
	}
	if layers[1][0].ID != "s2" || layers[2][0].ID != "s4" {
		t.Fatalf("layer order wrong: %v", layers)
	}
}

func TestTopoLayersCycle(t *testing.T) {
	steps := []Step{
		{ID: "a", Tool: "get_metric", DependsOn: []string{"c"}},
		{ID: "b", Tool: "get_metric", DependsOn: []string{"a"}},
		{ID: "c", Tool: "get_metric", DependsOn: []string{"b"}},
	}
	if _, err := topoLayers(steps); err == nil {
		t.Fatal("环应该被拒绝")
	}
}
