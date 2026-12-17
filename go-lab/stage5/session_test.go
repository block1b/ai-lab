package main

import (
	"testing"

	"github.com/cloudwego/eino/schema"
)

// 单个 SessionStore 内部按 threadID 隔离，不需要外层注册表。
func TestSingleStoreThreadIsolation(t *testing.T) {
	store := newSessionStore(6)
	store.Append("u1", schema.UserMessage("q1"), schema.AssistantMessage("a1", nil))
	store.Append("u2", schema.UserMessage("q2"), schema.AssistantMessage("a2", nil))

	if store.Len("u1") != 2 || store.Len("u2") != 2 {
		t.Fatalf("两个 thread 应各存一轮问答: u1=%d u2=%d", store.Len("u1"), store.Len("u2"))
	}
	got := store.History("u1")
	if len(got) != 2 || got[0].Content != "q1" || got[1].Content != "a1" {
		t.Fatalf("u1 历史串到 u2: %+v", got)
	}
	store.Clear("u1")
	if store.Len("u1") != 0 || store.Len("u2") != 2 {
		t.Fatal("Clear 一个 thread 不应影响另一个")
	}
}

// History 返回切片副本：外部 append / 改索引指向不会污染 Store 内部。
// 注意消息本身是指针共享（与 stage4 语义一致），这里验证的是切片结构隔离。
func TestHistoryReturnsSliceCopy(t *testing.T) {
	store := newSessionStore(6)
	store.Append("u1", schema.UserMessage("q1"), schema.AssistantMessage("a1", nil))
	got := store.History("u1")
	got[0] = schema.UserMessage("被替换")
	got = append(got, schema.UserMessage("新增"))
	if store.Len("u1") != 2 || store.History("u1")[0].Content != "q1" {
		t.Fatal("History 必须返回切片副本")
	}
}
