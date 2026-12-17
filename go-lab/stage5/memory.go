// stage5/memory.go — 读路径的短期记忆：窗口裁剪 + 摘要前置。
//
// Store 里的原文不动；这里只生成"喂给模型的视图"。
package main

import (
	"strings"

	"github.com/cloudwego/eino/schema"
)

// shortTermMemory 按"轮"裁剪（一轮 = user + assistant），避免拆散问答对。
type shortTermMemory struct {
	maxTurns       int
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

// trim 丢弃最早的超额消息对，返回丢弃条数。
func (m *shortTermMemory) trim() int {
	dropped := 0
	for len(m.messages)/2 > m.maxTurns {
		removed := m.messages[:2]
		m.messages = m.messages[2:]
		dropped += 2
		if m.summarizer != nil {
			part := m.summarizer(removed)
			if m.archiveSummary != "" {
				m.archiveSummary += "\n"
			}
			m.archiveSummary += part
		}
	}
	return dropped
}

// get 返回完整消息序列；若有摘要，前置一条 SystemMessage。
func (m *shortTermMemory) get() []*schema.Message {
	out := make([]*schema.Message, 0, len(m.messages)+1)
	if m.archiveSummary != "" {
		out = append(out, schema.SystemMessage("此前对话摘要："+m.archiveSummary))
	}
	return append(out, m.messages...)
}

func joinOriginal(msgs []*schema.Message) string {
	parts := make([]string, 0, len(msgs))
	for _, m := range msgs {
		parts = append(parts, m.Content)
	}
	return strings.Join(parts, " / ")
}
