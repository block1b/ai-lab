package main

import (
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
)

func TestBudgetTrimKeepsSystemAndNewest(t *testing.T) {
	b := Budget{MaxTokens: 12, Counter: runeCounter{}}
	msgs := []*schema.Message{
		schema.SystemMessage("sys"),
		schema.UserMessage(strings.Repeat("旧", 30)),
		schema.AssistantMessage(strings.Repeat("答", 30), nil),
		schema.UserMessage("新"),
	}
	got := b.trim(msgs)
	if len(got) >= len(msgs) {
		t.Fatalf("应发生裁剪: %d -> %d", len(msgs), len(got))
	}
	if got[0].Role != schema.System {
		t.Fatal("system 消息应保留")
	}
	if got[len(got)-1].Content != "新" {
		t.Fatal("最新消息应保留")
	}
}

func TestUsageAccumAddsEveryCall(t *testing.T) {
	u := &usageAccum{}
	u.add(10, 5)
	u.add(20, 7)
	p, c, n := u.snapshot()
	if p != 30 || c != 12 || n != 2 {
		t.Fatalf("每轮调用都要累加: p=%d c=%d n=%d", p, c, n)
	}
}
