// stage5/budget.go — 成本护栏：上下文预算裁剪 + 真实 token 记账。
package main

import (
	"context"
	"sync"
	"unicode/utf8"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

// TokenCounter 可替换的计数接口；接线上模型时可注入 tiktoken 精确计数。
type TokenCounter interface {
	Count(string) int
}

// runeCounter 离线粗估：rune/4，中文偏保守（宁可多算不超预算）。
type runeCounter struct{}

func (runeCounter) Count(s string) int { return (utf8.RuneCountInString(s) + 3) / 4 }

// Budget 对"组装后的完整上下文"生效，不是入口/出口的事后检查。
type Budget struct {
	MaxTokens int
	Counter   TokenCounter
}

func (b Budget) estimate(msgs []*schema.Message) int {
	total := 0
	for _, m := range msgs {
		if m != nil {
			total += b.Counter.Count(m.Content)
		}
	}
	return total
}

// trim 是最后防线：正常情况下读路径 shortTermMemory 已用事实抽取把历史压进预算，
// 这里只兜底极端情况（摘要注入后仍超、单条消息异常大）。
// 策略：system 永久保留；其余从新到旧累加，单条超预算则跳过（不 break），
// 因为更早的消息可能更短、放得下。最新一条（当前问题）无条件保留——丢了它模型无法作答。
func (b Budget) trim(msgs []*schema.Message) []*schema.Message {
	if b.MaxTokens <= 0 || b.estimate(msgs) <= b.MaxTokens {
		return msgs
	}
	system := make([]*schema.Message, 0, 1)
	rest := make([]*schema.Message, 0, len(msgs))
	for _, m := range msgs {
		if m != nil && m.Role == schema.System {
			system = append(system, m)
		} else {
			rest = append(rest, m)
		}
	}
	used := 0
	for _, m := range system {
		used += b.Counter.Count(m.Content)
	}
	kept := make([]*schema.Message, 0, len(rest))
	for i := len(rest) - 1; i >= 0; i-- {
		c := b.Counter.Count(rest[i].Content)
		// 最新一条必须留；更早的若放不下就跳过，继续看更前面的短消息。
		if i != len(rest)-1 && used+c > b.MaxTokens {
			continue
		}
		used += c
		kept = append([]*schema.Message{rest[i]}, kept...)
	}
	return append(system, kept...)
}

// usageAccum 累加每次 LLM 调用返回的真实 token，不只是最后一轮。
type usageAccum struct {
	mu         sync.Mutex
	Prompt     int
	Completion int
	Calls      int
}

func (u *usageAccum) add(prompt, completion int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.Prompt += prompt
	u.Completion += completion
	u.Calls++
}

func (u *usageAccum) snapshot() (int, int, int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.Prompt, u.Completion, u.Calls
}

// meteredModel 包装 ToolCallingChatModel：拦截 Generate 读 ResponseMeta.Usage。
// WithTools 会返回新实例，必须把 usageAccum 指针传下去，否则绑定工具后记账丢失。
type meteredModel struct {
	model.ToolCallingChatModel
	usage *usageAccum
}

func (m *meteredModel) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	resp, err := m.ToolCallingChatModel.Generate(ctx, input, opts...)
	if err == nil && resp != nil && resp.ResponseMeta != nil && resp.ResponseMeta.Usage != nil {
		u := resp.ResponseMeta.Usage
		m.usage.add(u.PromptTokens, u.CompletionTokens)
	}
	return resp, err
}

func (m *meteredModel) WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	inner, err := m.ToolCallingChatModel.WithTools(tools)
	if err != nil {
		return nil, err
	}
	return &meteredModel{ToolCallingChatModel: inner, usage: m.usage}, nil
}
