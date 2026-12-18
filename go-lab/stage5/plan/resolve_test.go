package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

func TestResolveArgsTypedAndEmbedded(t *testing.T) {
	done := map[string]*StepResult{
		"s1": {StepID: "s1", Output: `{"year":2024,"metric":"revenue","value":12.8}`},
	}
	cases := []struct {
		name string
		args string
		want string // 期望解析后 JSON 的关键片段
	}{
		{"数字按原类型注入", `{"current":"{{s1.value}}"}`, `"current":12.8`},
		{"静态与引用混合", `{"current":"{{s1.value}}","previous":10}`, `"previous":10`},
		{"文本内嵌拼接", `{"expr":"营收 {{s1.value}} 亿元"}`, `"expr":"营收 12.8 亿元"`},
		{"嵌套字段", `{"x":"{{s1.data.value}}"}`, ""}, // 该用例单独测错误
	}
	for _, c := range cases[:3] {
		t.Run(c.name, func(t *testing.T) {
			got, err := resolveArgs(c.args, done)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(got, c.want) {
				t.Fatalf("解析结果 %s 不含 %s", got, c.want)
			}
			// 数字类型断言：解析后 current 必须是 number 而非 string
			var obj map[string]any
			_ = json.Unmarshal([]byte(got), &obj)
			if c.name == "数字按原类型注入" {
				if _, ok := obj["current"].(float64); !ok {
					t.Fatalf("current 应保持 number 类型，实际 %T: %s", obj["current"], got)
				}
			}
		})
	}
}

func TestResolveArgsRejects(t *testing.T) {
	done := map[string]*StepResult{
		"s1": {StepID: "s1", Output: `{"value":12.8}`},
		"bad": {StepID: "bad", Error: "工具失败"},
		"txt": {StepID: "txt", Output: "自然语言输出"},
	}
	cases := []struct {
		name string
		args string
		key  string
	}{
		{"上游未完成", `{"x":"{{s9.value}}"}`, "尚未完成"},
		{"上游失败", `{"x":"{{bad.value}}"}`, "失败或跳过"},
		{"上游输出非JSON", `{"x":"{{txt.value}}"}`, "不是 JSON"},
		{"字段不存在", `{"x":"{{s1.nope}}"}`, "不存在"},
		{"嵌套路径中间非对象", `{"x":"{{s1.value.deep}}"}`, "不是 JSON 对象"},
		{"含引用但非法JSON", `{"x":"{{s1.value}}"`, "合法 JSON"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := resolveArgs(c.args, done)
			if err == nil || !strings.Contains(err.Error(), c.key) {
				t.Fatalf("期望错误含 %q，实际 %v", c.key, err)
			}
		})
	}
}

func TestResolveArgsNoRefIsNoop(t *testing.T) {
	args := `{"expression":"1+2"}`
	got, err := resolveArgs(args, nil)
	if err != nil || got != args {
		t.Fatalf("无引用应原样返回: got=%s err=%v", got, err)
	}
}

// echoTool 把收到的 args 原样输出，用于验证执行链路里注入的是插值后的值。
type echoTool struct{ got string }

func (e *echoTool) Info(context.Context) (*schema.ToolInfo, error) { return nil, nil }
func (e *echoTool) InvokableRun(_ context.Context, in string, _ ...tool.Option) (string, error) {
	e.got = in
	return in, nil
}

func TestDataDependencyInjectedIntoExecutor(t *testing.T) {
	echo := &echoTool{}
	tools := fakeTools()
	tools["echo"] = echo
	cfg := execConfig{Tools: tools, Timeout: time.Second}
	steps := []Step{
		{ID: "s1", Tool: "get_metric", Args: `{"year":2024,"metric":"revenue"}`},
		{ID: "s2", Tool: "echo", Args: `{"current":"{{s1.value}}"}`, DependsOn: []string{"s1"}},
	}
	ctx := withTrace(context.Background(), newPlanTrace("data-dep", nil))
	results, err := executeDAG(ctx, steps, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if results[0].Error != "" || results[1].Error != "" {
		t.Fatalf("执行失败: s1=%s s2=%s", results[0].Error, results[1].Error)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(echo.got), &got); err != nil {
		t.Fatal(err)
	}
	if v, ok := got["current"].(float64); !ok || v != 12.8 {
		t.Fatalf("注入值不对: %s", echo.got)
	}
}

func TestDataDependencyUnresolvedIsBusinessError(t *testing.T) {
	cfg := execConfig{Tools: map[string]tool.InvokableTool{"echo": &echoTool{}}, Timeout: time.Second}
	// s2 引用了 s1，但没声明依赖 → 同层执行时 s1 尚未完成 → 引用解析失败
	steps := []Step{
		{ID: "s1", Tool: "echo", Args: `{}`},
		{ID: "s2", Tool: "echo", Args: `{"x":"{{s1.value}}"}`},
	}
	ctx := withTrace(context.Background(), newPlanTrace("unresolved", nil))
	results, err := executeDAG(ctx, steps, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if results[1].Error == "" || !strings.Contains(results[1].Error, "尚未完成") {
		t.Fatalf("应标记引用未完成的业务错误，实际 %q", results[1].Error)
	}
}
