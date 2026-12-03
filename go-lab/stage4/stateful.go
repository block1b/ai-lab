// stage4 有状态会话：对标 Python 版 graph.py::build_stateful_agent + run_with_thread。
//
// Python 用 create_react_agent(checkpointer=InMemorySaver) 按 thread_id 隔离会话。
// Go 版 Eino 的 react.Agent 没有直接的 checkpointer 参数（ExportGraph 虽可用，
// 但 checkpoint 要在 Compile 期注入 store，Agent 内部已编译）。
// 因此这里用更透明的做法：自己维护 threadID → []*schema.Message 的历史，
// 每次调用把历史一起喂给 Agent，把新的一问一答追加回去。
// 这正是 InMemorySaver 的本质——区别只是 Go 版把它写在明面上，看得见。
package stage4

import (
	"context"
	"fmt"
	"sync"

	"github.com/cloudwego/eino/schema"
)

// SessionStore 会话历史存储：线程安全的 threadID → 消息列表。
// 生产环境可换成 Redis / 数据库；接口不变。
type SessionStore struct {
	mu       sync.RWMutex
	sessions map[string][]*schema.Message
	maxTurns int // 每会话保留的最大轮数（0=不裁剪）
}

func NewSessionStore(maxTurns int) *SessionStore {
	return &SessionStore{sessions: make(map[string][]*schema.Message), maxTurns: maxTurns}
}

// History 返回某会话的历史副本（避免外部改动内部切片）。
func (s *SessionStore) History(threadID string) []*schema.Message {
	s.mu.RLock()
	defer s.mu.RUnlock()
	src := s.sessions[threadID]
	out := make([]*schema.Message, len(src))
	copy(out, src)
	return out
}

// Append 追加一轮问答，并按 maxTurns 裁剪最早的轮。
func (s *SessionStore) Append(threadID string, user, assistant *schema.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[threadID] = append(s.sessions[threadID], user, assistant)
	if s.maxTurns > 0 {
		for len(s.sessions[threadID])/2 > s.maxTurns {
			s.sessions[threadID] = s.sessions[threadID][2:]
		}
	}
}

// Clear 清空某会话。
func (s *SessionStore) Clear(threadID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, threadID)
}

func (s *SessionStore) Len(threadID string) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.sessions[threadID])
}

// GenerateFunc 是 Agent 调用的最小适配签名。
// *react.Agent 用闭包适配：func(ctx, msgs) { return ag.Generate(ctx, msgs) }。
type GenerateFunc func(ctx context.Context, msgs []*schema.Message) (*schema.Message, error)

// StatefulAgent 带会话记忆的 Agent：SessionStore + 一个生成函数。
type StatefulAgent struct {
	generate GenerateFunc
	store    *SessionStore
}

func NewStatefulAgent(generate GenerateFunc, store *SessionStore) *StatefulAgent {
	if store == nil {
		store = NewSessionStore(6)
	}
	return &StatefulAgent{generate: generate, store: store}
}

// RunWithThread 在指定会话里提问：带上历史 → 调 Agent → 存回新的一轮。
func (sa *StatefulAgent) RunWithThread(ctx context.Context, threadID, question string) (string, error) {
	history := sa.store.History(threadID)
	msgs := append(history, schema.UserMessage(question))
	resp, err := sa.generate(ctx, msgs)
	if err != nil {
		return "", err
	}
	answer := resp.Content
	sa.store.Append(threadID, schema.UserMessage(question), schema.AssistantMessage(answer, nil))
	return answer, nil
}

// ───────────────────────── 离线自测 ─────────────────────────

// fakeRunner 假 Agent：回显"收到 N 条历史 + 当前问题"，验证历史确实被带上。
func fakeRunner(ctx context.Context, msgs []*schema.Message) (*schema.Message, error) {
	last := msgs[len(msgs)-1].Content
	return schema.AssistantMessage(fmt.Sprintf("历史%d条；回答:%s", len(msgs)-1, last), nil), nil
}

// StatefulSelfTest 离线自测（零成本）：验证 thread 隔离与历史累积。
func StatefulSelfTest() {
	fmt.Println("=== 阶段4 有状态会话自测（离线，零成本）===")
	sa := NewStatefulAgent(fakeRunner, NewSessionStore(6))

	q1, _ := sa.RunWithThread(context.Background(), "user-A", "第一问")
	q2, _ := sa.RunWithThread(context.Background(), "user-A", "第二问")
	fmt.Printf("[会话A] 第1次: %s\n", q1)
	fmt.Printf("[会话A] 第2次: %s  ← 带上第1轮历史\n", q2)

	other, _ := sa.RunWithThread(context.Background(), "user-B", "另一问")
	fmt.Printf("[会话B] %s  ← 独立历史，不受A影响\n", other)

	// 裁剪验证
	small := NewStatefulAgent(fakeRunner, NewSessionStore(1))
	for i := 1; i <= 3; i++ {
		_, _ = small.RunWithThread(context.Background(), "t", fmt.Sprintf("问%d", i))
	}
	fmt.Printf("[裁剪] maxTurns=1 时保留消息数=%d（最多2条）\n", small.store.Len("t"))
}
