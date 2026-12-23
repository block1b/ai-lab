package main

import (
	"context"
	"reflect"
	"testing"

	"github.com/cloudwego/eino/schema"
)

func TestPlanBatches(t *testing.T) {
	cases := []struct {
		name  string
		specs []string
		cs    []RouteContract
		want  [][]string
	}{
		{
			name:  "无依赖退化为单批并发",
			specs: []string{"researcher", "calculator"},
			cs:    defaultContracts,
			want:  [][]string{{"researcher", "calculator"}},
		},
		{
			name:  "链式依赖逐批展开",
			specs: []string{"a", "b", "c"},
			cs: []RouteContract{
				{Name: "a"},
				{Name: "b", DependsOn: []string{"a"}},
				{Name: "c", DependsOn: []string{"b"}},
			},
			want: [][]string{{"a"}, {"b"}, {"c"}},
		},
		{
			name:  "多依赖合流",
			specs: []string{"a", "b", "d"},
			cs: []RouteContract{
				{Name: "a"},
				{Name: "b", DependsOn: []string{"a"}},
				{Name: "d", DependsOn: []string{"a", "b"}},
			},
			want: [][]string{{"a"}, {"b"}, {"d"}},
		},
		{
			name:  "依赖未选中则忽略",
			specs: []string{"calculator"},
			cs:    []RouteContract{{Name: "calculator", DependsOn: []string{"researcher"}}},
			want:  [][]string{{"calculator"}},
		},
		{
			name:  "依赖环不丢专家不阻塞",
			specs: []string{"a", "b", "c"},
			cs: []RouteContract{
				{Name: "a", DependsOn: []string{"b"}},
				{Name: "b", DependsOn: []string{"a"}},
				{Name: "c"},
			},
			want: [][]string{{"c"}, {"a", "b"}},
		},
		{name: "空输入", specs: nil, cs: nil, want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := planBatches(tc.specs, tc.cs)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("planBatches = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRuleRouteAttachesBatches(t *testing.T) {
	cs := []RouteContract{
		{Name: "researcher", Inputs: []string{"分析", "风险"}, Use: "检索原文"},
		{Name: "calculator", Inputs: []string{"分析", "营收"}, DependsOn: []string{"researcher"}, Use: "计算"},
	}
	d, err := ruleRoute(routeContext{Contracts: cs, MinConfidence: 0.6}, "分析")
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"researcher"}, {"calculator"}}
	if !reflect.DeepEqual(d.Batches, want) {
		t.Fatalf("规则路由未附着分批计划: got=%v want=%v (decision=%+v)", d.Batches, want, d)
	}
	if !sameSet(d.Specialists, []string{"researcher", "calculator"}) {
		t.Fatalf("扁平专家集合应保持不变: %v", d.Specialists)
	}
}

func TestModelRouteAttachesBatches(t *testing.T) {
	cs := []RouteContract{
		{Name: "researcher", Use: "检索原文"},
		{Name: "calculator", DependsOn: []string{"researcher"}, Use: "计算"},
	}
	stub := &stubRouteModel{responses: []*schema.Message{
		submitRouteMsg(`{"specialists":["calculator","researcher"],"reason":"复合问题","confidence":0.9}`),
	}}
	route, err := modelRouteFn(stub, cs, 0.6, 0)
	if err != nil {
		t.Fatal(err)
	}
	d, err := route(context.Background(), supRequest{Question: "分析营收增长和风险"})
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"researcher"}, {"calculator"}}
	if !reflect.DeepEqual(d.Batches, want) {
		t.Fatalf("模型路由也应按契约分批: got=%v want=%v", d.Batches, want)
	}
}

func TestDispatchBatchesBackgroundVisible(t *testing.T) {
	rc, backgroundSeen := batchRunConfig()
	reply, tr, err := run(context.Background(), rc, "batch-1", "分析营收增长和风险")
	if err != nil {
		t.Fatalf("分批 run 失败: %v", err)
	}
	if !*backgroundSeen {
		t.Error("后一批 calculator 未稳定读到前一批 researcher 写入背景的 evidence")
	}
	if len(reply.Evidence) != 2 {
		t.Errorf("应汇总两批专家的 evidence: %+v", reply.Evidence)
	}
	spans := tr.SpecialistSpans()
	if len(spans) != 2 {
		t.Fatalf("应有 2 个 specialist span: %+v", spans)
	}
	if spans[0].Batch != 1 || spans[0].Specialist != "researcher" ||
		spans[1].Batch != 2 || spans[1].Specialist != "calculator" {
		t.Errorf("span 批次顺序应为 researcher(batch1) → calculator(batch2): %+v", spans)
	}
}

func TestDispatchSpecialistsFallbackSingleBatch(t *testing.T) {
	rc, _ := batchRunConfig()
	rc.Specialist = func(ctx context.Context, s *specialist, question, background string) (*expertResult, error) {
		return &expertResult{Specialist: s.Name, Answer: "ok", Evidence: "evidence-" + s.Name,
			Status: "ok", Confidence: 0.9}, nil
	}
	d := routeDecision{Specialists: []string{"researcher", "calculator"}, Confidence: 0.9}
	results := dispatchSpecialists(context.Background(), rc, d, hostSpanID, nil)
	if len(results) != 2 {
		t.Fatalf("Batches 为空时应回退单批并发: %d", len(results))
	}
	for i, want := range d.Specialists {
		if results[i].Specialist != want {
			t.Errorf("结果顺序应按 specialists 稳定: [%d]=%s want=%s", i, results[i].Specialist, want)
		}
	}
}

func TestDescribeIncludesDependsOn(t *testing.T) {
	c := RouteContract{Name: "calculator", Use: "计算", DependsOn: []string{"researcher"}}
	if got := c.Describe(); got == "" || !containsSub(got, "依赖: researcher") {
		t.Errorf("Describe 应把分批依赖暴露给 Host: %s", got)
	}
}
