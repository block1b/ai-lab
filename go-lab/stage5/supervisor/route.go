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
// Batches 为按契约 DependsOn 分好的派发批次（批内并发、批间串行）；
// 为空时派发层回退为单批 Specialists。
type routeDecision struct {
	Specialists []string   `json:"specialists"`
	Batches     [][]string `json:"batches,omitempty"`
	Reason      string     `json:"reason"`
	Confidence  float64    `json:"confidence"`
	Fallback    bool       `json:"fallback,omitempty"` // 走了兜底（反问或单专家）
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
	b.WriteString("必须通过调用 submit_route 工具提交 specialists/reason/confidence 三个参数，不要只在正文描述路由决策。")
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
		// 只绑定了 submit_route 一个工具，ToolChoiceForced 即强制走工具调用；
		// 参数形状仍由 ToolInfo 的 JSON Schema 约束，parseRoute 再做业务校验。
		resp, err := bound.Generate(ctx, msgs, model.WithToolChoice(schema.ToolChoiceForced))
		if err != nil {
			return routeDecision{}, err
		}
		in, perr := parseRoute(resp, valid)
		if perr == nil {
			d := decide(routeInput{Specialists: in.Specialists, Reason: in.Reason, Confidence: in.Confidence}, minConfidence)
			return withBatches(d, contracts), nil
		}
		lastErr = perr
		msgs = append(msgs,
			resp,
			schema.UserMessage("上次 submit_route 未通过校验："+perr.Error()+"。请按专家契约重新提交。"))
	}
	return routeDecision{}, lastErr
}

// modelRouteFn 把真实 Host 模型路由包装成可注入 runConfig.Route 的函数。
// 组装时一次性绑定 submit_route 严格 schema；每次 run 只传问题与阈值，
// 因此 buildSupervisorGraph 的 routeNode 无需改动即可在规则路由与模型路由间切换。
//
// 生产用法（替代默认 ruleRoute）：
//
//	route, err := modelRouteFn(meteredHost, defaultContracts, 0.6, 1)
//	if err != nil { return err }
//	rc.Route = route
func modelRouteFn(base model.ToolCallingChatModel, contracts []RouteContract,
	minConfidence float64, maxRetry int) (routeFuncForRun, error) {
	info, err := routeToolSchema()
	if err != nil {
		return nil, fmt.Errorf("生成 submit_route schema 失败: %w", err)
	}
	bound, err := base.WithTools([]*schema.ToolInfo{info})
	if err != nil {
		return nil, fmt.Errorf("Host 绑定 submit_route 失败: %w", err)
	}
	return func(ctx context.Context, req supRequest) (routeDecision, error) {
		return routeViaModel(ctx, bound, contracts, req.Question, minConfidence, maxRetry)
	}, nil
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
