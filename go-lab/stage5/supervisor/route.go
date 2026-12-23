// supervisor/route.go — Host 路由：严格 schema 的 submit_route + 不确定兜底。
//
// stage4 的 Host 把"转交给谁"建模成工具调用，但工具描述是含糊 IntendedUse，
// 且 Eino host 包把它编译成黑盒，无法插入评测/兜底/循环检测。这里自建：
//   - 路由决策走严格 schema 工具（submit_route），解析失败可重试；
//   - 契约作为工具目录注入（可判定），不是含糊自然语言；
//   - confidence 低于阈值时不硬派，兜底给单专家 / 反问。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/schema"
)

// routeInput 是 submit_route 的参数契约：必须由模型填齐。
// specialists 是要派发的专家名，reason 为分派理由，confidence ∈ [0,1]。
type routeInput struct {
	Specialists []string `json:"specialists" jsonschema:"required,minItems=1" jsonschema_description:"要派发的专家名列表，可多个"`
	Reason      string   `json:"reason" jsonschema:"required" jsonschema_description:"分派理由，引用问题里的事实"`
	Confidence  float64  `json:"confidence" jsonschema:"required" jsonschema_description:"对本次分派的置信度 0-1"`
}

// routeDecision 路由结果：confirmed 为是否高置信度确认派发。
type routeDecision struct {
	Specialists []string `json:"specialists"`
	Reason      string   `json:"reason"`
	Confidence  float64  `json:"confidence"`
	Fallback    bool     `json:"fallback,omitempty"` // 走了兜底（反问或单专家）
}

// routeToolSchema 从 struct 反射 schema，构造 ToolInfo 供 WithTools 绑定。
func routeToolSchema() (*schema.ToolInfo, error) {
	t, err := utils.InferTool("submit_route", "提交路由决策：按专家契约选择要派发的专家。", func(_ context.Context, _ *routeInput) (string, error) {
		return "", nil
	})
	if err != nil {
		return nil, err
	}
	return t.Info(context.Background())
}

// buildHostPrompt 把可判定契约拼进 Host system prompt。
func buildHostPrompt(contracts []RouteContract, minConfidence float64) string {
	var b strings.Builder
	b.WriteString("你是财报分析主管。根据用户问题，调用 submit_route 选择专家。\n")
	b.WriteString("专家契约（name / 用途 / 接受特征 / 产出 / 不接受）：\n")
	for _, c := range contracts {
		b.WriteString("- " + c.Describe() + "\n")
	}
	fmt.Fprintf(&b, "一次可派多个专家（无依赖则并发）。%s\n",
		"置信度低于 "+fmt.Sprintf("%.2f", minConfidence)+" 时，说明不确定原因，不要硬派。")
	b.WriteString("只提交参数，不要在正文写 JSON。")
	return b.String()
}

// parseRoute 从模型消息里取 submit_route 的 ToolCall，严格解析参数。
func parseRoute(msg *schema.Message, valid map[string]bool) (routeInput, error) {
	if msg == nil || len(msg.ToolCalls) == 0 {
		return routeInput{}, fmt.Errorf("模型未调用 submit_route")
	}
	var raw string
	for _, tc := range msg.ToolCalls {
		if tc.Function.Name == "submit_route" {
			raw = tc.Function.Arguments
			break
		}
	}
	if raw == "" {
		return routeInput{}, fmt.Errorf("未找到 submit_route 调用")
	}
	var in routeInput
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		return routeInput{}, fmt.Errorf("submit_route 参数非法 JSON: %w", err)
	}
	if len(in.Specialists) == 0 {
		return routeInput{}, fmt.Errorf("specialists 不能为空")
	}
	seen := map[string]bool{}
	for _, name := range in.Specialists {
		if !valid[name] {
			return routeInput{}, fmt.Errorf("未知专家 %q", name)
		}
		if seen[name] {
			return routeInput{}, fmt.Errorf("专家 %q 重复", name)
		}
		seen[name] = true
	}
	if in.Confidence < 0 || in.Confidence > 1 {
		return routeInput{}, fmt.Errorf("confidence 超出 0-1: %v", in.Confidence)
	}
	return in, nil
}

// routeViaModel 用真实 Host 模型做路由（含 submit_route 严格 schema 绑定与解析重试）。
func routeViaModel(ctx context.Context, bound model.ToolCallingChatModel, contracts []RouteContract,
	question string, minConfidence float64, maxRetry int) (routeDecision, error) {
	msgs := []*schema.Message{
		schema.SystemMessage(buildHostPrompt(contracts, minConfidence)),
		schema.UserMessage(question),
	}
	valid := make(map[string]bool, len(contracts))
	for _, c := range contracts {
		valid[c.Name] = true
	}
	var lastErr error
	for attempt := 0; attempt <= maxRetry; attempt++ {
		resp, err := bound.Generate(ctx, msgs)
		if err != nil {
			return routeDecision{}, err
		}
		in, perr := parseRoute(resp, valid)
		if perr == nil {
			return decide(routeInput{Specialists: in.Specialists, Reason: in.Reason, Confidence: in.Confidence}, minConfidence), nil
		}
		lastErr = perr
		msgs = append(msgs,
			resp,
			schema.UserMessage("上次 submit_route 未通过校验："+perr.Error()+"。请按专家契约重新提交。"))
	}
	return routeDecision{}, lastErr
}

// decide 应用置信度阈值：低置信度不硬派，兜底给契约匹配度最高的单专家。
func decide(in routeInput, minConfidence float64) routeDecision {
	if in.Confidence >= minConfidence {
		return routeDecision{Specialists: in.Specialists, Reason: in.Reason, Confidence: in.Confidence}
	}
	// 不确定时：只保留第一个专家做单点尝试，并标注 fallback，避免多专家误派放大错误。
	one := in.Specialists[0]
	return routeDecision{
		Specialists: []string{one}, Reason: in.Reason, Confidence: in.Confidence,
		Fallback: true,
	}
}
