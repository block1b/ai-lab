package tools

import (
	"context"
	"strings"
	"testing"

)

func TestValidate_AcceptValid(t *testing.T) {
	valid := []interface{ Validate() error }{
		CalcInput{Expression: "100*1.28"},
		CalcInput{Expression: "(12.8-10)/10*100"},
		GrowthInput{Current: 12.8, Previous: 10},
		MetricInput{Year: 2024, Metric: "revenue"},
		SearchInput{Query: "风险提示"},
	}
	for i, in := range valid {
		if err := in.Validate(); err != nil {
			t.Errorf("valid[%d] 不应报错: %v", i, err)
		}
	}
}

func TestValidate_RejectInvalid(t *testing.T) {
	cases := []struct {
		name string
		in   interface{ Validate() error }
		want string // 错误信息里必须包含的片段
	}{
		{"空表达式", CalcInput{Expression: "   "}, "不能为空"},
		{"非法字符", CalcInput{Expression: "__import__(\"os\")"}, "非法字符"},
		{"括号不配对-缺右", CalcInput{Expression: "(1+2"}, "缺少右括号"},
		{"括号不配对-多右", CalcInput{Expression: "1+2)"}, "右括号多于左括号"},
		{"上期为0", GrowthInput{Current: 12.8, Previous: 0}, "不能为 0"},
		{"年份未收录", MetricInput{Year: 1999, Metric: "revenue"}, "未收录"},
		{"指标不在值域", MetricInput{Year: 2024, Metric: "unknown"}, "不在值域"},
		{"指标为空", MetricInput{Year: 2024, Metric: ""}, "不能为空"},
		{"检索词为空", SearchInput{Query: "  "}, "不能为空"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.in.Validate()
			if err == nil {
				t.Fatalf("应报错但通过了")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("错误信息 %q 不含期望片段 %q", err.Error(), c.want)
			}
		})
	}
}

func TestValidate_CollectsMultipleErrors(t *testing.T) {
	// 一次返回全部违规项，方便模型一轮改对（与 stage2 Validate 行为一致）
	err := (MetricInput{Year: 1900, Metric: "bogus"}).Validate()
	if err == nil {
		t.Fatal("应报错")
	}
	msg := err.Error()
	if !strings.Contains(msg, "year=1900") || !strings.Contains(msg, "metric=") {
		t.Errorf("应同时报告 year 与 metric 两处错误，实际: %s", msg)
	}
	if !strings.Contains(msg, "; ") {
		t.Errorf("多错误应用分号拼接，实际: %s", msg)
	}
}

func TestToolFunctions_CallValidate(t *testing.T) {
	// 确认工具函数入口真的调用了 Validate，而不只是 struct 上有这个方法
	ctx := context.Background()
	all, err := BuildTools()
	if err != nil {
		t.Fatal(err)
	}
	invoke := func(name, args string) (string, error) {
		for _, t := range all {
			info, _ := t.Info(ctx)
			if info.Name == name {
				return t.InvokableRun(ctx, args)
			}
		}
		return "", nil
	}
	if _, err := invoke("calculate", `{"expression":"__import__(\"os\")"}`); err == nil {
		t.Error("calculate 应拦截非法字符")
	}
	if _, err := invoke("growth_rate", `{"current":12.8,"previous":0}`); err == nil {
		t.Error("growth_rate 应拦截 previous=0")
	}
	if _, err := invoke("get_metric", `{"year":1900,"metric":"bogus"}`); err == nil {
		t.Error("get_metric 应拦截非法年份与指标")
	}
	if _, err := invoke("rag_search", `{"query":""}`); err == nil {
		t.Error("rag_search 应拦截空 query")
	}
	// 合法调用仍正常
	out, err := invoke("growth_rate", `{"current":12.8,"previous":10}`)
	if err != nil || !strings.Contains(out, "28.0%") {
		t.Errorf("合法调用应返回 28.0%%，实际 out=%q err=%v", out, err)
	}
}

func TestBuildTools_SchemaHasEnumAndRequired(t *testing.T) {
	ctx := context.Background()
	all, err := BuildTools()
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range all {
		info, err := tool.Info(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if info.Name != "get_metric" {
			continue
		}
		if info.ParamsOneOf == nil {
			t.Fatal("get_metric 应有参数 schema")
		}
		js, err := info.ParamsOneOf.ToJSONSchema()
		if err != nil || js == nil {
			t.Fatalf("应能导出 JSON Schema: %v", err)
		}
		yearProp, ok := js.Properties.Get("year")
		if !ok || len(yearProp.Enum) != 2 {
			t.Errorf("year 应有 2 个 enum 值，实际: %+v", yearProp)
		}
		metricProp, ok := js.Properties.Get("metric")
		if !ok || len(metricProp.Enum) != 5 {
			t.Errorf("metric 应有 5 个 enum 值，实际: %+v", metricProp)
		}
		return
	}
	t.Fatal("未找到 get_metric 工具")
}
