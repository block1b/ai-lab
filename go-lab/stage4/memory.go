// stage4 记忆模块：对标 Python 版 memory.py（打卡表第 11-12 周）。
//
// 两类记忆对应两种需求：
//   - 短期：LLM 上下文有限，对话历史要"窗口管理"——保留最近 N 轮，
//     更早的压成摘要塞回 SystemMessage，否则 token 爆炸。
//   - 长期：把对话中产生的结论写进向量库，下次按语义取回——
//     和 stage3 的 RAG 是同一套机制，区别是写入的是"结论"而非"文档"。
package stage4

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/cloudwego/eino/components/embedding"
	"github.com/cloudwego/eino/schema"
)

// ───────────────────────── 短期记忆 ─────────────────────────

// ShortTermMemory 对话历史窗口。
// MaxTurns 按"轮"计（一轮 = 一条 Human + 一条 AI）；超出的最早一轮被丢弃。
// Summarizer 可选：传入一个函数把被丢弃的轮压成摘要，拼进 ArchiveSummary。
type ShortTermMemory struct {
	MaxTurns      int
	Messages      []*schema.Message
	ArchiveSummary string
	Summarizer    func([]*schema.Message) string
}

func NewShortTermMemory(maxTurns int) *ShortTermMemory {
	if maxTurns <= 0 {
		maxTurns = 6
	}
	return &ShortTermMemory{MaxTurns: maxTurns}
}

// Add 追加一条消息。
func (m *ShortTermMemory) Add(msg *schema.Message) {
	m.Messages = append(m.Messages, msg)
}

// Trim 丢弃最早的超额消息对，返回丢弃的条数。
// 注意：按"2 条 = 1 轮"裁剪，避免把一问一答拆散。
func (m *ShortTermMemory) Trim() int {
	dropped := 0
	for len(m.Messages)/2 > m.MaxTurns {
		removed := m.Messages[:2]
		m.Messages = m.Messages[2:]
		dropped += 2
		if m.Summarizer != nil {
			part := m.Summarizer(removed)
			if m.ArchiveSummary != "" {
				m.ArchiveSummary += "\n"
			}
			m.ArchiveSummary += part
		}
	}
	return dropped
}

// Get 返回喂给模型的完整消息序列：若有摘要，前置一条 SystemMessage。
func (m *ShortTermMemory) Get() []*schema.Message {
	out := make([]*schema.Message, 0, len(m.Messages)+1)
	if m.ArchiveSummary != "" {
		out = append(out, schema.SystemMessage("此前对话摘要："+m.ArchiveSummary))
	}
	out = append(out, m.Messages...)
	return out
}

func (m *ShortTermMemory) Len() int { return len(m.Messages) }

// ───────────────────────── 长期记忆 ─────────────────────────

// fact 一条被记住的事实及其向量。
type fact struct {
	Text   string
	Source string
	Vector []float64
}

// LongTermMemory 基于向量的事实存储。
// 与 stage3 的 InMemoryStore 同理（余弦相似度），但存的是"对话结论"。
// 生产环境可替换为 Qdrant/Chroma，接口不变。
type LongTermMemory struct {
	Embedder embedding.Embedder
	Facts    []fact
}

func NewLongTermMemory(emb embedding.Embedder) *LongTermMemory {
	return &LongTermMemory{Embedder: emb}
}

// Remember 把一条事实写入记忆（向量化后存起来）。
func (m *LongTermMemory) Remember(ctx context.Context, text, source string) error {
	vecs, err := m.Embedder.EmbedStrings(ctx, []string{text})
	if err != nil {
		return fmt.Errorf("事实向量化失败: %w", err)
	}
	if len(vecs) != 1 {
		return fmt.Errorf("期望 1 条向量，实际 %d 条", len(vecs))
	}
	m.Facts = append(m.Facts, fact{Text: text, Source: source, Vector: vecs[0]})
	return nil
}

// Recall 按语义相似度取回 Top-K 条事实。
func (m *LongTermMemory) Recall(ctx context.Context, query string, k int) ([]string, error) {
	if len(m.Facts) == 0 {
		return []string{}, nil
	}
	vecs, err := m.Embedder.EmbedStrings(ctx, []string{query})
	if err != nil || len(vecs) == 0 {
		if err != nil {
			return nil, fmt.Errorf("查询向量化失败: %w", err)
		}
		return nil, fmt.Errorf("查询未返回向量")
	}
	qv := vecs[0]
	type scored struct {
		text string
		sim  float64
	}
	ranked := make([]scored, 0, len(m.Facts))
	for _, f := range m.Facts {
		ranked = append(ranked, scored{text: f.Text, sim: cosine(qv, f.Vector)})
	}
	// 简单插入排序（事实数量通常很小；大库交给向量数据库）
	for i := 1; i < len(ranked); i++ {
		for j := i; j > 0 && ranked[j].sim > ranked[j-1].sim; j-- {
			ranked[j], ranked[j-1] = ranked[j-1], ranked[j]
		}
	}
	if k <= 0 || k > len(ranked) {
		k = len(ranked)
	}
	out := make([]string, 0, k)
	for i := 0; i < k; i++ {
		out = append(out, ranked[i].text)
	}
	return out, nil
}

// cosine 余弦相似度，维度不一致时按较短的长度算并给出保护。
func cosine(a, b []float64) float64 {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	var dot, na, nb float64
	for i := 0; i < n; i++ {
		dot += a[i] * b[i]
		na += a[i] * a[i]
		nb += b[i] * b[i]
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

// ───────────────────────── 离线自测 ─────────────────────────

// fakeEmbedder 确定性假向量（零成本），用于离线演示长期记忆的"写入→取回"。
// 只做教学：真实场景请用 config.NewEmbeddings()。
type fakeEmbedder struct{ Dim int }

func (f fakeEmbedder) EmbedStrings(_ context.Context, texts []string, _ ...embedding.Option) ([][]float64, error) {
	out := make([][]float64, 0, len(texts))
	for _, t := range texts {
		v := make([]float64, f.Dim)
		runes := []rune(strings.ToLower(t))
		for i, r := range runes {
			v[int(r)%f.Dim] += 1
			if i+1 < len(runes) {
				v[int(runes[i+1])%f.Dim] += 0.5
			}
		}
		out = append(out, v)
	}
	return out, nil
}

// MemorySelfTest 离线自测（零成本，无需 API Key）。
func MemorySelfTest() {
	fmt.Println("=== 阶段4 记忆自测（离线，零成本）===")

	// 短期：塞 6 轮，窗口只留 2 轮
	st := NewShortTermMemory(2)
	for i := 0; i < 6; i++ {
		st.Add(schema.UserMessage(fmt.Sprintf("问题%d", i)))
		st.Add(schema.AssistantMessage(fmt.Sprintf("回答%d", i), nil))
	}
	dropped := st.Trim()
	fmt.Printf("[短期] 丢弃 %d 条，剩余 %d 条（%d 轮）\n", dropped, st.Len(), st.Len()/2)
	fmt.Printf("[短期] 保留内容: %v\n", messageContents(st.Get()))

	// 带摘要的压缩
	st2 := NewShortTermMemory(1)
	st2.Summarizer = func(msgs []*schema.Message) string {
		parts := make([]string, 0, len(msgs))
		for _, m := range msgs {
			parts = append(parts, m.Content)
		}
		return strings.Join(parts, " / ")
	}
	st2.Add(schema.UserMessage("问题A"))
	st2.Add(schema.AssistantMessage("回答A", nil))
	st2.Add(schema.UserMessage("问题B"))
	st2.Add(schema.AssistantMessage("回答B", nil))
	st2.Trim()
	fmt.Printf("[短期] 摘要压缩后 system: %q\n", st2.ArchiveSummary)

	// 长期：写入两条事实，按语义取回
	ctx := context.Background()
	lt := NewLongTermMemory(fakeEmbedder{Dim: 32})
	_ = lt.Remember(ctx, "星云智能2024年营收12.8亿元", "对话")
	_ = lt.Remember(ctx, "星云智能2024年净利润1.9亿元", "对话")
	recalled, err := lt.Recall(ctx, "2024年营收是多少", 1)
	if err != nil {
		fmt.Println("[长期] 取回失败:", err)
		return
	}
	fmt.Printf("[长期] 按语义取回 Top1: %v\n", recalled)
}

func messageContents(msgs []*schema.Message) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.Content)
	}
	return out
}
