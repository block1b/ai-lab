package main

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

// stubRouteModel 仅实现 routeViaModel 需要的 ToolCallingChatModel，
// 用来离线验证 modelRouteFn → buildSupervisorGraph.routeNode 的真实注入链路。
type stubRouteModel struct {
	tools     []*schema.ToolInfo
	responses []*schema.Message
	errs      []error
	opts      [][]model.Option
	calls     int
}

func (m *stubRouteModel) WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	m.tools = tools
	return m, nil
}

func (m *stubRouteModel) Generate(_ context.Context, _ []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	m.opts = append(m.opts, opts)
	i := m.calls
	m.calls++
	if i < len(m.errs) && m.errs[i] != nil {
		return nil, m.errs[i]
	}
	if i < len(m.responses) {
		return m.responses[i], nil
	}
	return nil, fmt.Errorf("stub 无更多回复: call=%d", i)
}

func (m *stubRouteModel) Stream(_ context.Context, _ []*schema.Message, _ ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	return nil, fmt.Errorf("stub 不支持 Stream")
}

func submitRouteMsg(args string) *schema.Message {
	return &schema.Message{
		Role: schema.Assistant,
		ToolCalls: []schema.ToolCall{{
			ID:       "1",
			Type:     "function",
			Function: schema.FunctionCall{Name: "submit_route", Arguments: args},
		}},
	}
}

func TestModelRouteFnBindsStrictTool(t *testing.T) {
	stub := &stubRouteModel{}
	fn, err := modelRouteFn(stub, defaultContracts, 0.6, 0)
	if err != nil || fn == nil {
		t.Fatalf("包装 modelRouteFn 失败: %v", err)
	}
	if len(stub.tools) != 1 || stub.tools[0].Name != "submit_route" {
		t.Fatalf("应绑定 submit_route 严格 schema: %+v", stub.tools)
	}
}

func TestBuildHostPromptRequiresToolCall(t *testing.T) {
	p := buildHostPrompt(defaultContracts, 0.6)
	for _, kw := range []string{"submit_route", "specialists/reason/confidence", "必须通过调用"} {
		if !strings.Contains(p, kw) {
			t.Errorf("host prompt 应指向工具调用本身，缺少 %q: %s", kw, p)
		}
	}
	if strings.Contains(p, "不要在正文写 JSON") {
		t.Errorf("不应再约束无关的正文 JSON 措辞: %s", p)
	}
}

func TestRouteViaModelForcesToolChoice(t *testing.T) {
	stub := &stubRouteModel{responses: []*schema.Message{
		submitRouteMsg(`{"specialists":["calculator"],"reason":"营收数值","confidence":0.9}`),
	}}
	route, err := modelRouteFn(stub, defaultContracts, 0.6, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := route(context.Background(), supRequest{Question: "2024 年营收是多少"}); err != nil {
		t.Fatal(err)
	}
	if len(stub.opts) != 1 {
		t.Fatalf("应只调用一次 Host: calls=%d", len(stub.opts))
	}
	got := model.GetCommonOptions(&model.Options{}, stub.opts[0]...)
	if got.ToolChoice == nil || *got.ToolChoice != schema.ToolChoiceForced {
		t.Errorf("应强制工具选择 ToolChoiceForced: %+v", got.ToolChoice)
	}
}

func TestModelRouteFnInjectedIntoGraph(t *testing.T) {
	stub := &stubRouteModel{responses: []*schema.Message{
		submitRouteMsg(`{"specialists":["researcher"],"reason":"风险问题","confidence":0.88}`),
	}}
	route, err := modelRouteFn(stub, defaultContracts, 0.6, 1)
	if err != nil {
		t.Fatal(err)
	}
	rc := offlineRunConfig(newMemBlackboard())
	rc.Route = route // 注入点：routeNode 经 routeRequest 优先调用 rc.Route

	reply, tr, err := run(context.Background(), rc, "mr-1", "公司面临哪些风险")
	if err != nil {
		t.Fatalf("模型路由注入后 run 失败: %v", err)
	}
	if len(reply.Specialist) != 1 || reply.Specialist[0] != "researcher" {
		t.Errorf("应按模型决策只派 researcher: %v", reply.Specialist)
	}
	if stub.calls != 1 {
		t.Errorf("Host 模型应调用一次: %d", stub.calls)
	}
	spans := tr.Snapshot()
	if len(spans) != 3 || spans[0].Phase != "route" || spans[0].Degraded {
		t.Errorf("route span 应直派不降级: %+v", spans)
	}
}

func TestModelRouteFnLowConfidenceFallback(t *testing.T) {
	stub := &stubRouteModel{responses: []*schema.Message{
		submitRouteMsg(`{"specialists":["researcher","calculator"],"reason":"不确定","confidence":0.3}`),
	}}
	route, err := modelRouteFn(stub, defaultContracts, 0.6, 0)
	if err != nil {
		t.Fatal(err)
	}
	rc := offlineRunConfig(newMemBlackboard())
	rc.Route = route
	reply, tr, err := run(context.Background(), rc, "mr-2", "营收增长和风险分别如何")
	if err != nil {
		t.Fatalf("低置信度兜底 run 失败: %v", err)
	}
	if len(reply.Specialist) != 1 {
		t.Errorf("低置信度应裁成单专家: %v", reply.Specialist)
	}
	spans := tr.Snapshot()
	if len(spans) == 0 || !spans[0].Degraded || spans[0].Status != "degraded" {
		t.Errorf("route span 应标 degraded: %+v", spans)
	}
}

func TestModelRouteFnParseRetry(t *testing.T) {
	stub := &stubRouteModel{responses: []*schema.Message{
		submitRouteMsg(`{"specialists":[],"reason":"非法空列表","confidence":0.9}`),
		submitRouteMsg(`{"specialists":["calculator"],"reason":"营收数值","confidence":0.9}`),
	}}
	route, err := modelRouteFn(stub, defaultContracts, 0.6, 1)
	if err != nil {
		t.Fatal(err)
	}
	rc := offlineRunConfig(newMemBlackboard())
	rc.Route = route
	reply, _, err := run(context.Background(), rc, "mr-3", "2024 年营收是多少")
	if err != nil {
		t.Fatalf("解析重试后应成功: %v", err)
	}
	if stub.calls != 2 {
		t.Errorf("应触发一次解析重试: calls=%d", stub.calls)
	}
	if len(reply.Specialist) != 1 || reply.Specialist[0] != "calculator" {
		t.Errorf("重试后应按修正结果派发: %v", reply.Specialist)
	}
}
