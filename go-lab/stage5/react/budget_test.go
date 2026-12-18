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

// 最后防线跳过超长条继续累加：更早的短消息能保住，且当前问题必须留。
func TestBudgetTrimSkipsOversizedKeepsShort(t *testing.T) {
	b := Budget{MaxTokens: 40, Counter: runeCounter{}}
	msgs := []*schema.Message{
		schema.SystemMessage("sys"),
		schema.UserMessage("短问题"),                              // 更早、短
		schema.AssistantMessage(strings.Repeat("巨", 200), nil), // 中间、超大
		schema.AssistantMessage("上轮简短回答", nil),                 // 较近、短
		schema.UserMessage("当前问题"),                             // 最新、必须留
	}
	got := b.trim(msgs)
	last := got[len(got)-1].Content
	if last != "当前问题" {
		t.Fatalf("当前问题必须保留: %q", last)
	}
	joined := ""
	for _, m := range got {
		joined += m.Content
	}
	if !strings.Contains(joined, "短问题") {
		t.Fatalf("跳过大消息后，更早的短消息应保住: %q", joined)
	}
	if strings.Contains(joined, strings.Repeat("巨", 10)) {
		t.Fatal("超大消息应被跳过")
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
