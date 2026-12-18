package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

// stubTool 只提供元数据，用于验证 prompt 随工具集变化。
type stubTool struct {
	info *schema.ToolInfo
	err  error
}

func (s *stubTool) Info(context.Context) (*schema.ToolInfo, error) { return s.info, s.err }
func (s *stubTool) InvokableRun(context.Context, string, ...tool.Option) (string, error) {
	return "", nil
}

func TestBuildPlanPromptUsesRegisteredTools(t *testing.T) {
	tools, err := buildTools()
	if err != nil {
		t.Fatal(err)
	}
	prompt, err := buildPlanPrompt(context.Background(), tools)
	if err != nil {
		t.Fatal(err)
	}
	// 工具名 + 真实参数字段都来自 Info()，不再由 prompt 硬编码
	for _, want := range []string{
		"calculate", "growth_rate", "get_metric", "rag_search",
		"expression", "current", "previous", "year", "metric", "query",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt 缺少 %q:\n%s", want, prompt)
		}
	}
	if !strings.Contains(prompt, "submit_plan") {
		t.Fatal("prompt 未要求调用 submit_plan")
	}
	if strings.Contains(prompt, "只能取 calculate/") {
		t.Fatal("仍残留硬编码工具名列表")
	}
}

func TestBuildPlanPromptFollowsToolSet(t *testing.T) {
	tools, err := buildTools()
	if err != nil {
		t.Fatal(err)
	}
	before, err := buildPlanPrompt(context.Background(), tools)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(before, "new_tool") {
		t.Fatal("基线 prompt 不应含 new_tool")
	}
	tools["new_tool"] = &stubTool{info: &schema.ToolInfo{Name: "new_tool", Desc: "新增工具"}}
	after, err := buildPlanPrompt(context.Background(), tools)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"new_tool", "新增工具"} {
		if !strings.Contains(after, want) {
			t.Fatalf("新增工具未反映到 prompt: %q", want)
		}
	}
}

func TestBuildPlanPromptStableAndErrors(t *testing.T) {
	tools, err := buildTools()
	if err != nil {
		t.Fatal(err)
	}
	a, err := buildPlanPrompt(context.Background(), tools)
	if err != nil {
		t.Fatal(err)
	}
	b, err := buildPlanPrompt(context.Background(), tools)
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatal("同一工具集应产出稳定 prompt（顺序固定）")
	}
	if _, err := buildPlanPrompt(context.Background(), nil); err == nil {
		t.Fatal("空工具集应报错")
	}
	bad := map[string]tool.InvokableTool{"bad": &stubTool{err: errors.New("boom")}}
	if _, err := buildPlanPrompt(context.Background(), bad); err == nil || !strings.Contains(err.Error(), "bad") {
		t.Fatalf("Info 失败应带工具名返回错误: %v", err)
	}
}
