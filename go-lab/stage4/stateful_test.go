package stage4

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
)

// captureGenerate 记录每次收到的 prompt，便于断言读路径的组装结果。
type captureGenerate struct {
	last  []*schema.Message
	calls int
}

func (c *captureGenerate) fn(_ context.Context, msgs []*schema.Message) (*schema.Message, error) {
	c.last = append([]*schema.Message(nil), msgs...)
	c.calls++
	// 回答带问题标记，便于断言"原文"确实进了保底摘要，而不是靠内容碰巧相同。
	return schema.AssistantMessage("ans-"+msgs[len(msgs)-1].Content, nil), nil
}

func runRounds(t *testing.T, sa *StatefulAgent, thread string, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if _, err := sa.RunWithThread(context.Background(), thread, fmt.Sprintf("q%d", i)); err != nil {
			t.Fatalf("第 %d 轮调用失败: %v", i, err)
		}
	}
}

// 存储层纪律：无论窗口多小，Store 都保留全部原文（source of truth 可逆）。
func TestStoreKeepsAllOriginals(t *testing.T) {
	store := NewSessionStore(1)
	for i := 0; i < 3; i++ {
		store.Append("t",
			schema.UserMessage(fmt.Sprintf("q%d", i)),
			schema.AssistantMessage(fmt.Sprintf("a%d", i), nil))
	}
	if got := store.Len("t"); got != 6 {
		t.Fatalf("Store 应保留全部原文 6 条，实际 %d", got)
	}
	if got := store.WindowHint(); got != 1 {
		t.Fatalf("WindowHint 应保留构造参数供读路径使用，实际 %d", got)
	}
}

// 摘要在读路径生效：前置为 system message，且不影响 Store 全文。
func TestSummaryPrependedOnReadPath(t *testing.T) {
	cap := &captureGenerate{}
	sa := NewStatefulAgent(cap.fn, NewSessionStore(1))
	var droppedTotal int
	sa.SetSummarizer(func(_ context.Context, dropped []*schema.Message) (string, error) {
		droppedTotal += len(dropped)
		return "早期结论：初始值=42", nil
	})
	runRounds(t, sa, "t", 3)

	if len(cap.last) == 0 || cap.last[0].Role != schema.System {
		t.Fatalf("首条应为 system 摘要，实际 %+v", cap.last)
	}
	if !strings.Contains(cap.last[0].Content, "早期结论：初始值=42") {
		t.Fatalf("摘要内容未前置: %q", cap.last[0].Content)
	}
	// 前两轮历史分别 0/1 轮，都不触发淘汰；第 3 轮有 2 轮历史，淘汰最早 1 对。
	if got := droppedTotal; got != 2 {
		t.Fatalf("三轮累计应淘汰 2 条（每次一对传给摘要器），实际 %d", got)
	}
	if last := cap.last[len(cap.last)-1]; last.Content != "q2" {
		t.Fatalf("末条应为当前问题 q2，实际 %q", last.Content)
	}
	if got := sa.store.Len("t"); got != 6 {
		t.Fatalf("Store 仍应保留全文 6 条，实际 %d", got)
	}
}

// 摘要失败不能中断对话，且必须降级保留原文——这是本次改造的关键回归点。
func TestSummaryFailureKeepsOriginals(t *testing.T) {
	cap := &captureGenerate{}
	sa := NewStatefulAgent(cap.fn, NewSessionStore(1))
	sa.SetSummarizer(func(_ context.Context, _ []*schema.Message) (string, error) {
		return "", errors.New("LLM timeout")
	})
	runRounds(t, sa, "t", 3) // 不因摘要失败而报错

	if len(cap.last) == 0 || !strings.Contains(cap.last[0].Content, "q0") {
		t.Fatalf("摘要失败时应降级为原文兜底，实际首条 %+v", cap.last[0])
	}
	if !strings.Contains(cap.last[0].Content, "ans-q0") {
		t.Fatal("保底摘要应包含被丢弃的 AI 回答原文（ans-q0）")
	}
	if got := sa.store.Len("t"); got != 6 {
		t.Fatalf("摘要失败不能影响原文落库，实际 %d 条", got)
	}
}

// 未配置摘要器时同样用原文兜底，不能静默丢历史。
func TestNoSummarizerFallback(t *testing.T) {
	cap := &captureGenerate{}
	sa := NewStatefulAgent(cap.fn, NewSessionStore(1))
	runRounds(t, sa, "t", 3) // 到第 3 轮才触发淘汰

	if len(cap.last) == 0 || !strings.Contains(cap.last[0].Content, "q0") {
		t.Fatalf("未配置摘要器时应原文兜底，实际首条 %+v", cap.last[0])
	}
	if !strings.Contains(cap.last[0].Content, "ans-q0") {
		t.Fatal("保底摘要应包含被丢弃的 AI 回答原文（ans-q0）")
	}
}

// thread 隔离：B 的 prompt 不应出现 A 的历史。
func TestThreadIsolation(t *testing.T) {
	cap := &captureGenerate{}
	sa := NewStatefulAgent(cap.fn, NewSessionStore(6))
	runRounds(t, sa, "A", 2)
	if _, err := sa.RunWithThread(context.Background(), "B", "独立问题"); err != nil {
		t.Fatal(err)
	}

	for _, m := range cap.last {
		if strings.Contains(m.Content, "q0") || strings.Contains(m.Content, "q1") {
			t.Fatalf("线程串话，B 的 prompt 含 A 的历史: %+v", cap.last)
		}
	}
	if got := sa.store.Len("A"); got != 4 {
		t.Fatalf("A 应保留 4 条原文，实际 %d", got)
	}
	if got := sa.store.Len("B"); got != 2 {
		t.Fatalf("B 应保留 2 条原文，实际 %d", got)
	}
}

// 窗口默认值：NewSessionStore(0) 时 StatefulAgent 用 6 轮，不退化成不裁剪。
func TestDefaultWindowTurns(t *testing.T) {
	sa := NewStatefulAgent(fakeRunner, NewSessionStore(0))
	if got := sa.windowTurns; got != 6 {
		t.Fatalf("默认窗口应为 6 轮，实际 %d", got)
	}
}
