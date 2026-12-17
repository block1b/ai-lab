package main

import (
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
)

// 窗口按"轮"裁剪，摘要前置为 SystemMessage，原文不被改写（maxTokens=0 时只看轮数）。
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

// 预算感知：未超轮数但超 token 时也要裁剪，把历史压进预算。
func TestShortTermMemoryBudgetDrivenTrim(t *testing.T) {
	m := newShortTermMemory(10) // 轮数上限很宽，只让预算触发
	m.maxTokens = 8
	m.counter = runeCounter{}
	m.summarizer = factExtractor
	m.add(schema.UserMessage("2023年营收10亿"))
	m.add(schema.AssistantMessage("结论：增长10%", nil))
	m.add(schema.UserMessage("2024年营收12.8亿"))
	m.add(schema.AssistantMessage("结论：增长28%", nil))

	dropped := m.trim()
	if dropped < 2 {
		t.Fatalf("超预算应至少淘汰一轮，实际丢弃 %d 条", dropped)
	}
	if !strings.Contains(m.archiveSummary, "12.8亿") && !strings.Contains(m.archiveSummary, "10亿") {
		t.Fatalf("关键数字应被抽进摘要: %s", m.archiveSummary)
	}
}

// 事实抽取 vs 原文拼接：含数字时抽取应显著更短，且保住数字与结论。
func TestFactExtractorCompresses(t *testing.T) {
	msgs := []*schema.Message{
		schema.UserMessage("请分析财报。"),
		schema.AssistantMessage("营收12.8亿元，同比增长28%。毛利率35%。整体表现良好，管理层表示满意。", nil),
	}
	raw := joinOriginal(msgs)
	fact := factExtractor(msgs)
	counter := runeCounter{}
	if counter.Count(fact) >= counter.Count(raw) {
		t.Fatalf("事实抽取应比原文短: fact=%d raw=%d (%s)", counter.Count(fact), counter.Count(raw), fact)
	}
	for _, must := range []string{"12.8亿", "28%", "35%"} {
		if !strings.Contains(fact, must) {
			t.Fatalf("摘要丢失关键事实 %q: %s", must, fact)
		}
	}
}

// 无数字时降级为原文拼接，信息不凭空消失。
func TestFactExtractorFallsBackToOriginal(t *testing.T) {
	msgs := []*schema.Message{schema.UserMessage("你好"), schema.AssistantMessage("你好，请问需要什么帮助", nil)}
	if got := factExtractor(msgs); got != joinOriginal(msgs) {
		t.Fatalf("无数字应降级为原文拼接: %s", got)
	}
}
