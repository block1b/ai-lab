// stage4 有状态会话：对标 Python 版 graph.py::build_stateful_agent + run_with_thread。
//
// Python 用 create_react_agent(checkpointer=InMemorySaver) 按 thread_id 隔离会话。
// Go 版 Eino 的 react.Agent 没有直接的 checkpointer 参数（ExportGraph 虽可用，
// 但 checkpoint 要在 Compile 期注入 store，Agent 内部已编译）。
// 因此这里用更透明的做法：自己维护 threadID → []*schema.Message 的历史，
// 每次调用把历史一起喂给 Agent，把新的一问一答追加回去。
// 这正是 InMemorySaver 的本质——区别只是 Go 版把它写在明面上，看得见。
//
// 分层原则（本次改造的核心）：
//   - SessionStore 是 source of truth：只忠实追加原文，不裁剪、不摘要，
//     保证可恢复/可回放/可随时更换摘要策略。
//   - 窗口裁剪与摘要发生在读路径（RunWithThread 组装 prompt 时），
//     复用 memory.go 的 ShortTermMemory。摘要失败不影响持久化。
package stage4

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/cloudwego/eino/schema"
)

// SessionStore 会话历史存储：线程安全的 threadID → 消息列表。
// 生产环境可换成 Redis / 数据库；接口不变。
//
// 职责边界：只存原文。早期版本在 Append 里按 maxTurns 硬裁剪，
// 会让历史永久丢失、不可恢复，且逼迫写路径承担上下文工程职责——已移除。
type SessionStore struct {
	mu       sync.RWMutex
	sessions map[string][]*schema.Message
	// windowHint 只是"给 StatefulAgent 的默认窗口轮数"，Store 自身永不裁剪。
	// 保留构造参数以兼容既有调用点 NewSessionStore(6)。
	windowHint int
}

func NewSessionStore(maxTurns int) *SessionStore {
	return &SessionStore{sessions: make(map[string][]*schema.Message), windowHint: maxTurns}
}

// WindowHint 返回构造时指定的默认窗口轮数；0 表示交给 StatefulAgent 用默认值。
func (s *SessionStore) WindowHint() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.windowHint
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

// Append 只追加一轮问答原文。不做裁剪、不做摘要——这是存储层的纪律。
func (s *SessionStore) Append(threadID string, user, assistant *schema.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[threadID] = append(s.sessions[threadID], user, assistant)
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

// Summarizer 读路径摘要器：把被窗口淘汰的轮压成一段文本。
// 典型实现是调 LLM（可带 ctx 取消）；返回 error 时 StatefulAgent 自动降级为
// "原文拼接"兜底，保证上下文不丢信息，也不影响本轮对话落库。
type Summarizer func(ctx context.Context, dropped []*schema.Message) (string, error)

// StatefulAgent 带会话记忆的 Agent：SessionStore（忠实存） + 读路径窗口/摘要。
type StatefulAgent struct {
	generate    GenerateFunc
	store       *SessionStore
	windowTurns int        // 读路径保留的最近轮数
	summarize   Summarizer // 可选；nil 时用原文拼接兜底
}

func NewStatefulAgent(generate GenerateFunc, store *SessionStore) *StatefulAgent {
	if store == nil {
		store = NewSessionStore(6)
	}
	turns := store.WindowHint()
	if turns <= 0 {
		turns = 6
	}
	return &StatefulAgent{generate: generate, store: store, windowTurns: turns}
}

// SetSummarizer 注入读路径摘要器（通常在启动时装配，不要在请求中改）。
func (sa *StatefulAgent) SetSummarizer(s Summarizer) { sa.summarize = s }

// buildContext 读路径：窗口裁剪 + 摘要，返回喂给模型的消息序列。
// Store 里的原文完全不受影响——摘要是"渲染视图"，不是"改写数据库"。
func (sa *StatefulAgent) buildContext(ctx context.Context, history []*schema.Message) []*schema.Message {
	window := NewShortTermMemory(sa.windowTurns)
	window.Summarizer = func(dropped []*schema.Message) string {
		if sa.summarize != nil {
			if summary, err := sa.summarize(ctx, dropped); err == nil && strings.TrimSpace(summary) != "" {
				return summary
			}
		}
		// 降级：未配置摘要器 / LLM 失败 / 空结果 → 原文拼接兜底。
		// 牺牲的是 token 压缩率，保住的是信息完整性。
		return joinOriginal(dropped)
	}
	for _, m := range history {
		window.Add(m)
	}
	window.Trim()       // 裁剪 + 生成 ArchiveSummary
	return window.Get() // 若有摘要，已前置为 SystemMessage
}

// joinOriginal 把消息内容拼成一段，用作摘要失败时的保底摘要。
func joinOriginal(msgs []*schema.Message) string {
	parts := make([]string, 0, len(msgs))
	for _, m := range msgs {
		parts = append(parts, m.Content)
	}
	return strings.Join(parts, " / ")
}

// RunWithThread 在指定会话里提问：读路径组装窗口 → 调 Agent → 写路径只追加原文。
func (sa *StatefulAgent) RunWithThread(ctx context.Context, threadID, question string) (string, error) {
	history := sa.store.History(threadID)
	msgs := append(sa.buildContext(ctx, history), schema.UserMessage(question))
	resp, err := sa.generate(ctx, msgs)
	if err != nil {
		return "", err
	}
	answer := resp.Content
	// 只追加原文：摘要在下一轮的读路径重新生成，策略可随时替换。
	sa.store.Append(threadID, schema.UserMessage(question), schema.AssistantMessage(answer, nil))
	return answer, nil
}

// ───────────────────────── 离线自测 ─────────────────────────

// fakeRunner 假 Agent：回显"收到 N 条历史 + 当前问题"，验证历史确实被带上。
func fakeRunner(ctx context.Context, msgs []*schema.Message) (*schema.Message, error) {
	last := msgs[len(msgs)-1].Content
	return schema.AssistantMessage(fmt.Sprintf("历史%d条；回答:%s", len(msgs)-1, last), nil), nil
}

// StatefulSelfTest 离线自测（零成本）：验证 thread 隔离、Store 忠实存、读路径裁剪+摘要。
func StatefulSelfTest() {
	fmt.Println("=== 阶段4 有状态会话自测（离线，零成本）===")
	sa := NewStatefulAgent(fakeRunner, NewSessionStore(6))

	q1, _ := sa.RunWithThread(context.Background(), "user-A", "第一问")
	q2, _ := sa.RunWithThread(context.Background(), "user-A", "第二问")
	fmt.Printf("[会话A] 第1次: %s\n", q1)
	fmt.Printf("[会话A] 第2次: %s  ← 带上第1轮历史\n", q2)

	other, _ := sa.RunWithThread(context.Background(), "user-B", "另一问")
	fmt.Printf("[会话B] %s  ← 独立历史，不受A影响\n", other)

	// 窗口验证：Store 保留全部原文；读路径才做裁剪与摘要
	small := NewStatefulAgent(fakeRunner, NewSessionStore(1))
	for i := 1; i <= 3; i++ {
		_, _ = small.RunWithThread(context.Background(), "t", fmt.Sprintf("问%d", i))
	}
	ctxMsgs := small.buildContext(context.Background(), small.store.History("t"))
	fmt.Printf("[存储] maxTurns=1 时 Store 仍保留全文 %d 条（不裁剪、可回放）\n", small.store.Len("t"))
	fmt.Printf("[上下文] 读路径组装 %d 条（含摘要 system 1 条），首条角色=%s\n", len(ctxMsgs), ctxMsgs[0].Role)
}
