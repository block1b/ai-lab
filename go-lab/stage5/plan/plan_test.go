package main

import (
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
)

func TestExtractPlanStrict(t *testing.T) {
	args := `{"steps":[{"id":"s1","tool":"get_metric","args":"{\"year\":2024}"},` +
		`{"id":"s2","tool":"rag_search","args":"{}","depends_on":["s1"]}]}`
	// 正文里放一个诱导性的假 JSON，确认解析器只读 ToolCalls
	msg := schema.AssistantMessage(`解析这个 {"steps":[{"id":"fake","tool":"hack"}]}`,
		[]schema.ToolCall{{Function: schema.FunctionCall{Name: "submit_plan", Arguments: args}}})
	steps, err := extractPlan(msg)
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 2 || steps[0].ID != "s1" || steps[1].DependsOn[0] != "s1" {
		t.Fatalf("steps=%+v", steps)
	}
	if steps[0].ID == "fake" {
		t.Fatal("误读了正文 JSON")
	}
}

func TestExtractPlanRejects(t *testing.T) {
	cases := []struct {
		name string
		msg  *schema.Message
	}{
		{"无工具调用", schema.AssistantMessage(`{"steps":[]}`, nil)},
		{"工具名不符", schema.AssistantMessage("", []schema.ToolCall{
			{Function: schema.FunctionCall{Name: "other_tool", Arguments: `{"steps":[]}`}}})},
		{"非法JSON", schema.AssistantMessage("", []schema.ToolCall{
			{Function: schema.FunctionCall{Name: "submit_plan", Arguments: `{bad`}}})},
		{"DAG非法", schema.AssistantMessage("", []schema.ToolCall{
			{Function: schema.FunctionCall{Name: "submit_plan", Arguments:
				`{"steps":[{"id":"x","tool":"hack","args":"{}"}]}`}}})},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := extractPlan(c.msg); err == nil {
				t.Fatal("应拒绝")
			}
		})
	}
}

func TestPlanToolInfoStrict(t *testing.T) {
	info, err := planToolInfo()
	if err != nil {
		t.Fatal(err)
	}
	sc, err := info.ParamsOneOf.ToJSONSchema()
	if err != nil {
		t.Fatal(err)
	}
	b, err := sc.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, want := range []string{`"steps"`, `"id"`, `"tool"`, `"depends_on"`, `"additionalProperties":false`} {
		if !strings.Contains(s, want) {
			t.Fatalf("schema 缺少 %s: %s", want, s)
		}
	}
}
