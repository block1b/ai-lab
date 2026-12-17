package main

import (
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
)

// 窗口按"轮"裁剪，摘要前置为 SystemMessage，原文不被改写。
func TestShortTermMemoryTrimAndSummary(t *testing.T) {
	m := newShortTermMemory(1)
	m.summarizer = joinOriginal
	for i := 0; i < 3; i++ {
		m.add(schema.UserMessage("问题" + string(rune('A'+i))))
		m.add(schema.AssistantMessage("回答"+string(rune('A'+i)), nil))
	}
	dropped := m.trim()
	if dropped != 4 {
		t.Fatalf("3 轮保留 1 轮应丢弃 4 条，实际 %d", dropped)
	}
	out := m.get()
	if len(out) != 3 || out[0].Role != schema.System {
		t.Fatalf("应有 1 条摘要 + 2 条原文，实际 %d 条", len(out))
	}
	if !strings.Contains(out[0].Content, "问题A") {
		t.Fatalf("摘要应含被淘汰轮的内容: %s", out[0].Content)
	}
	if m.archiveSummary == "" {
		t.Fatal("摘要未生成")
	}
}
