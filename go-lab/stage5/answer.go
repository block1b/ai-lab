// stage5/answer.go — 结构化收口：submit_answer 工具 + 校验 + 反馈重试。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// submitInput 是 submit_answer 的参数 Schema，即最终答案的 Structured Output。
type submitInput struct {
	Conclusion string `json:"conclusion" jsonschema:"required" jsonschema_description:"一句话结论，必须包含具体数字"`
	Evidence   string `json:"evidence" jsonschema:"required" jsonschema_description:"支撑结论的数字与计算过程"`
	Source     string `json:"source" jsonschema:"required" jsonschema_description:"数据来源：工具名或财报原文"`
	Confidence string `json:"confidence" jsonschema:"required,enum=high,enum=medium,enum=low" jsonschema_description:"置信度 high/medium/low"`
}

func (s *submitInput) validate() error {
	var missing []string
	if strings.TrimSpace(s.Conclusion) == "" {
		missing = append(missing, "conclusion")
	}
	if !strings.ContainsAny(s.Evidence, "0123456789") {
		missing = append(missing, "evidence(需含数字)")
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
	Conclusion string `json:"conclusion"`
	Evidence   string `json:"evidence"`
	Source     string `json:"source"`
	Confidence string `json:"confidence"`
	Attempts   int    `json:"attempts"`
}

// submitFn 由 utils.InferTool 转成 Eino 工具；只序列化，校验放在外层以形成反馈重试。
func submitFn(_ context.Context, in *submitInput) (string, error) {
	b, err := json.Marshal(in)
	if err != nil {
		return "", err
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
		Conclusion: in.Conclusion, Evidence: in.Evidence,
		Source: in.Source, Confidence: in.Confidence,
	}, nil
}
