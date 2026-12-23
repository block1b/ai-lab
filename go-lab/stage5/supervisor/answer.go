// supervisor/answer.go — Host 汇总：只基于 evidence，事实核验 + 拒答出口。
//
// 专家结构化输出 {answer, evidence, source, confidence}；Host 不读专家的自由正文，
// 只把 evidence 拼进汇总上下文，避免专家幻觉正文污染最终答案。汇总后做事实核验：
// 答案里的数字必须能在 evidence 里找到，否则拒答而不是编造。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

type supervisorReply struct {
	Answer     string          `json:"answer"`
	Refused    bool            `json:"refused"`
	Status     string          `json:"status"` // ok / insufficient_evidence / partial
	Specialist []string        `json:"specialist"`
	Unbacked   []string        `json:"unbacked,omitempty"`
	Evidence   []evidenceItem  `json:"evidence"`
	Degraded   []string        `json:"degraded,omitempty"`
}

type evidenceItem struct {
	Specialist string `json:"specialist"`
	Source     string `json:"source"`
	Text       string `json:"text"`
}

// buildEvidenceContext 只拼 evidence + source，过滤掉无证据/已降级的专家正文。
// 这是"Host 只基于 evidence 汇总"的落地点。
func buildEvidenceContext(results []*expertResult) (string, []evidenceItem) {
	var b strings.Builder
	var items []evidenceItem
	for _, r := range results {
		if r == nil || strings.TrimSpace(r.Evidence) == "" {
			continue
		}
		b.WriteString(fmt.Sprintf("[%s] evidence: %s\n", r.Specialist, r.Evidence))
		if r.Source != "" {
			b.WriteString(fmt.Sprintf("[%s] source: %s\n", r.Specialist, r.Source))
		}
		items = append(items, evidenceItem{Specialist: r.Specialist, Source: r.Source, Text: r.Evidence})
	}
	return b.String(), items
}

// digits 抽取所有数字 token（用于事实核验，复用 plan 的"答案数字必须在证据里"口径）。
func digits(s string) map[string]bool {
	out := map[string]bool{}
	var cur strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' || r == '.' {
			cur.WriteRune(r)
		} else if cur.Len() > 0 {
			out[cur.String()] = true
			cur.Reset()
		}
	}
	if cur.Len() > 0 {
		out[cur.String()] = true
	}
	return out
}

// verifyAnswer 核验答案数字是否都能在 evidence 中找到，返回无据数字列表。
func verifyAnswer(answer, evidenceText string) []string {
	evDigits := digits(evidenceText)
	var unbacked []string
	for d := range digits(answer) {
		if !evDigits[d] {
			unbacked = append(unbacked, d)
		}
	}
	return unbacked
}

// sumFn 可注入的汇总函数。
type sumFunc func(ctx context.Context, question, evidence string, results []*expertResult) (string, error)

// defaultSumFn 用汇总模型基于 evidence 生成答案。
func defaultSumFn(cm model.BaseChatModel) sumFunc {
	return func(ctx context.Context, question, evidence string, results []*expertResult) (string, error) {
		sys := "你是财报分析主管。只依据下面 evidence 汇总答案，不要引入 evidence 之外的数字或事实。\n" +
			"若 evidence 不足以回答问题，明确说'数据不足，无法回答'，不要编造。"
		msgs := []*schema.Message{
			schema.SystemMessage(sys),
			schema.UserMessage("用户问题：" + question + "\n\n可用 evidence：\n" + evidence),
		}
		resp, err := cm.Generate(ctx, msgs)
		if err != nil {
			return "", err
		}
		return resp.Content, nil
	}
}

// summarize 编排汇总：拼 evidence → 调 sumFn → 事实核验 → 组装 reply。
func summarize(ctx context.Context, rc *runConfig, question string,
	results []*expertResult) (supervisorReply, error) {
	tr := supTraceFromCtx(ctx)
	span := tr.NewSpan(hostSpanID, "summarize", "", "evidence-summary")
	reply := supervisorReply{Status: "ok"}
	for _, r := range results {
		if r != nil {
			reply.Specialist = append(reply.Specialist, r.Specialist)
			if r.Status != "ok" {
				reply.Degraded = append(reply.Degraded, r.Specialist+":"+r.Status)
			}
		}
	}
	evidenceText, items := buildEvidenceContext(results)
	reply.Evidence = items

	if strings.TrimSpace(evidenceText) == "" {
		reply.Refused = true
		reply.Status = "insufficient_evidence"
		reply.Answer = "数据不足：没有专家给出可用证据，无法回答，请勿据此下结论。"
		tr.Add(span)
		return reply, nil
	}

	fn := rc.Sum
	if fn == nil {
		fn = func(ctx context.Context, question, evidence string, _ []*expertResult) (string, error) {
			// 无模型/离线兜底：直接返回 evidence 原文拼接，绝不编造。
			return evidence, nil
		}
	}
	answer, err := fn(ctx, question, evidenceText, results)
	if err != nil {
		span.Status = "error"
		span.Error = err.Error()
		tr.Add(span)
		return reply, err
	}
	unbacked := verifyAnswer(answer, evidenceText)
	if len(unbacked) > 0 {
		reply.Refused = true
		reply.Status = "insufficient_evidence"
		reply.Unbacked = unbacked
		reply.Answer = "答案中的数字 " + strings.Join(unbacked, ",") + " 无法在专家证据中找到，已拒答以避免编造。"
	} else {
		reply.Answer = answer
		if len(reply.Degraded) > 0 {
			reply.Status = "partial"
			reply.Answer += "\n（注意：部分专家不可用，答案可能不完整：" + strings.Join(reply.Degraded, "、") + "）"
		}
	}
	tr.Add(span)
	return reply, nil
}

// marshalReply 输出紧凑 JSON，供 CLI 打印。
func marshalReply(r supervisorReply) string {
	b, _ := json.MarshalIndent(r, "", "  ")
	return string(b)
}
