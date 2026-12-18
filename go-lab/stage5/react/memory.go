// stage5/memory.go — 读路径的短期记忆：预算感知的窗口裁剪 + 事实抽取压缩。
//
// Store 里的原文不动；这里只生成"喂给模型的视图"。
// 压缩职责集中在读路径：超轮数或超 token 预算时淘汰最早一轮，
// 被丢弃的内容经 summarizer 做有损压缩后进摘要，而不是直接消失。
package main

import (
	"regexp"
	"strings"

	"github.com/cloudwego/eino/schema"
)

// shortTermMemory 按"轮"裁剪（一轮 = user + assistant），避免拆散问答对；
// 同时受 maxTokens 约束（0 表示不按预算裁剪）。两者任一超限即淘汰最早一轮。
type shortTermMemory struct {
	maxTurns       int
	maxTokens      int
	counter        TokenCounter
	messages       []*schema.Message
	archiveSummary string
	summarizer     func([]*schema.Message) string
}

func newShortTermMemory(maxTurns int) *shortTermMemory {
	if maxTurns <= 0 {
		maxTurns = defaultWindowTurns
	}
	return &shortTermMemory{maxTurns: maxTurns}
}

func (m *shortTermMemory) add(msg *schema.Message) {
	m.messages = append(m.messages, msg)
}

// estimate 估算当前视图 token：摘要也算，因为它会作为 system 消息进上下文。
func (m *shortTermMemory) estimate() int {
	if m.counter == nil {
		return 0
	}
	total := 0
	if m.archiveSummary != "" {
		total += m.counter.Count(m.archiveSummary)
	}
	for _, msg := range m.messages {
		total += m.counter.Count(msg.Content)
	}
	return total
}

// trim 淘汰最早的超额轮，被淘汰内容经 summarizer 压缩进摘要，返回丢弃条数。
func (m *shortTermMemory) trim() int {
	dropped := 0
	for len(m.messages) >= 2 {
		overTurns := len(m.messages)/2 > m.maxTurns
		overBudget := m.maxTokens > 0 && m.counter != nil && m.estimate() > m.maxTokens
		if !overTurns && !overBudget {
			break
		}
		removed := m.messages[:2]
		m.messages = m.messages[2:]
		dropped += 2
		if m.summarizer != nil {
			part := m.summarizer(removed)
			if part != "" {
				if m.archiveSummary != "" {
					m.archiveSummary += "\n"
				}
				m.archiveSummary += part
				// 摘要作为 system 会被 Budget 永久保留，必须自带上限：
				// 最多占预算一半，按事实行丢弃最旧的，保证留给当前对话的空间。
				m.capSummary()
			}
		}
	}
	return dropped
}

// capSummary 把摘要压到 maxTokens 的一半以内，按行丢弃最旧事实。
func (m *shortTermMemory) capSummary() {
	if m.counter == nil || m.maxTokens <= 0 || m.archiveSummary == "" {
		return
	}
	limit := m.maxTokens / 2
	if limit <= 0 || m.counter.Count(m.archiveSummary) <= limit {
		return
	}
	lines := strings.Split(m.archiveSummary, "\n")
	for len(lines) > 1 && m.counter.Count(m.archiveSummary) > limit {
		lines = lines[1:] // 丢最旧的一行事实
		m.archiveSummary = strings.Join(lines, "\n")
	}
	// 单行仍超限时按 rune 硬截：保留行首（"事实:" 与最早的数字在最前），
	// 而不是从尾部截取——后者会把关键数字切掉。
	if m.counter.Count(m.archiveSummary) > limit {
		runes := []rune(m.archiveSummary)
		maxRunes := limit * 4 // runeCounter 的近似逆运算
		if maxRunes < len(runes) {
			m.archiveSummary = string(runes[:maxRunes])
		}
	}
}

// get 返回完整消息序列；若有摘要，前置一条 SystemMessage。
func (m *shortTermMemory) get() []*schema.Message {
	out := make([]*schema.Message, 0, len(m.messages)+1)
	if m.archiveSummary != "" {
		out = append(out, schema.SystemMessage("此前对话摘要（事实抽取）：\n"+m.archiveSummary))
	}
	return append(out, m.messages...)
}

// numberRe 抓带单位的数字片段，作为"必须保留的事实"判据。
var numberRe = regexp.MustCompile(`\d+(?:\.\d+)?\s*(?:%|亿|万|千|元|倍|个)?`)

// factExtractor 事实抽取摘要：只保留含数字的句子，去重后拼成紧凑摘要。
// 相比 joinOriginal 的原文拼接，压缩比高得多——这是"有损压缩"而非"换个地方塞原文"。
func factExtractor(msgs []*schema.Message) string {
	facts := make([]string, 0)
	seen := make(map[string]bool)
	for _, msg := range msgs {
		for _, sent := range splitSentences(msg.Content) {
			s := strings.TrimSpace(sent)
			if s == "" || !numberRe.MatchString(s) || seen[s] {
				continue
			}
			seen[s] = true
			facts = append(facts, s)
		}
	}
	if len(facts) == 0 {
		// 无数字可抽，退化为原文拼接，保证信息不凭空消失。
		return joinOriginal(msgs)
	}
	return "事实: " + strings.Join(facts, "；")
}

// splitSentences 按中文标点切句，逗号不断（避免把"12.8亿，增长28%"拆散）。
func splitSentences(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		switch r {
		case '。', '；', ';', '\n', '！', '？', '!', '?':
			return true
		}
		return false
	})
}

// joinOriginal 原文拼接：无数字可抽时的保真降级路径。
func joinOriginal(msgs []*schema.Message) string {
	parts := make([]string, 0, len(msgs))
	for _, m := range msgs {
		parts = append(parts, m.Content)
	}
	return strings.Join(parts, " / ")
}
