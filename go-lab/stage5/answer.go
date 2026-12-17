// stage5/answer.go — 结构化收口：submit_answer 工具 + 校验 + 反馈重试。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// 答案状态：ok = 有数据支撑；insufficient_evidence = 工具无相关数据，合法拒答。
const (
	statusOK     = "ok"
	statusRefuse = "insufficient_evidence"
)

// submitInput 是 submit_answer 的参数 Schema，即最终答案的 Structured Output。
//
// 严格 schema（模型层约束）：InferTool 把 tag 反射成 JSON Schema 交给模型，
// 所有字段 required，status / confidence 限定 enum，Reflector 默认禁止额外字段。
//
// 注意 evidence 上不再放静态 pattern=[0-9]：pattern 是无条件约束，会挡住
// insufficient_evidence 这条合法拒答路径。"仅 status=ok 才需要数字"属于跨字段
// 条件约束，InferTool 的字段级 tag 表达不了，故下沉到 validate() 做应用层校验。
// schema 层只是模型可见契约，真正的最后防线一直是 validate()。
type submitInput struct {
	Status     string `json:"status" jsonschema:"required,enum=ok,enum=insufficient_evidence" jsonschema_description:"结论状态：ok=有数据支撑；insufficient_evidence=工具无相关数据，无法得出结论时拒答"`
	Conclusion string `json:"conclusion" jsonschema:"required,minLength=1" jsonschema_description:"一句话结论；拒答时说明缺少什么数据"`
	Evidence   string `json:"evidence" jsonschema:"required,minLength=1" jsonschema_description:"支撑结论的数字与计算过程；status=ok 时必须含数字，拒答时填无可用数据"`
	Source     string `json:"source" jsonschema:"required,minLength=1" jsonschema_description:"数据来源：工具名或财报原文；拒答时填已尝试的工具名"`
	Confidence string `json:"confidence" jsonschema:"required,enum=high,enum=medium,enum=low" jsonschema_description:"置信度 high/medium/low；拒答时应为 low"`
}

func (s *submitInput) validate() error {
	var missing []string
	switch s.Status {
	case statusOK, statusRefuse:
	default:
		missing = append(missing, "status(需 ok/insufficient_evidence)")
	}
	if strings.TrimSpace(s.Conclusion) == "" {
		missing = append(missing, "conclusion")
	}
	if strings.TrimSpace(s.Evidence) == "" {
		missing = append(missing, "evidence")
	} else if s.Status == statusOK && !strings.ContainsAny(s.Evidence, "0123456789") {
		// 条件约束：只有声称有数据支撑时才强制数字，拒答路径不逼模型编数。
		missing = append(missing, "evidence(ok 时需含数字)")
	}
	if strings.TrimSpace(s.Source) == "" {
		missing = append(missing, "source")
	}
	switch s.Confidence {
	case "high", "medium", "low":
	default:
		missing = append(missing, "confidence(需 high/medium/low)")
	}
	if len(missing) > 0 {
		return fmt.Errorf("提交字段不合要求: %s", strings.Join(missing, "、"))
	}
	return nil
}

// finalAnswer 对外交付的结构化答案。
type finalAnswer struct {
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	Evidence   string `json:"evidence"`
	Source     string `json:"source"`
	Confidence string `json:"confidence"`
	Attempts   int    `json:"attempts"`
}

// isRefusal 供调用方区分正常答案与拒答，避免把拒答当成成功答案消费。
func (a finalAnswer) isRefusal() bool { return a.Status == statusRefuse }

// submitFn 由 utils.InferTool 转成 Eino 工具；只序列化，校验放在外层以形成反馈重试。
//
// submit_answer 命中 ToolReturnDirectly：一旦返回原生 error，Eino ToolsNode 会让
// 本批 ToolMessage 全部不产出、整图直接失败，外层 parseAnswer 与 insufficient_evidence
// 收口都会被绕过。故与 govMiddleware 同策略——序列化异常也转成字符串结果 + nil error，
// 回落成一条合法拒答，让流程走到 direct_return，由外层 parseAnswer 兜底。
func submitFn(_ context.Context, in *submitInput) (string, error) {
	b, err := json.Marshal(in)
	if err != nil {
		return fmt.Sprintf(`{"status":%q,"conclusion":"答案序列化失败，无法提交","evidence":"无可用数据","source":"submit_answer","confidence":"low"}`, statusRefuse), nil
	}
	return string(b), nil
}

// parseAnswer 从 agent 返回的 ToolMessage 中解析 submit_answer 的 JSON 并校验。
func parseAnswer(content string) (finalAnswer, error) {
	var in submitInput
	if err := json.Unmarshal([]byte(content), &in); err != nil {
		return finalAnswer{}, fmt.Errorf("submit_answer 输出不是合法 JSON: %w", err)
	}
	if err := in.validate(); err != nil {
		return finalAnswer{}, err
	}
	return finalAnswer{
		Status: in.Status, Conclusion: in.Conclusion, Evidence: in.Evidence,
		Source: in.Source, Confidence: in.Confidence,
	}, nil
}
