// Package gateway 实现模型网关：多模型路由、限流、重试、语义缓存、用量与成本统计。
// 对标 J14547 JD："模型网关与统一调用层，支持多模型适配、路由、限流、重试、
// 缓存、用量统计和成本治理"——这一节是 JD 原文的逐条落地。
package gateway

import (
	"context"
	"fmt"
	"sync"
	"time"

	"companykb/internal/embed"
	"companykb/internal/model"
)

// Price 每百万 token 单价（人民币），可配置。
type Price struct {
	InputPerM  float64
	OutputPerM float64
}

// Pricing 默认价格表（示例值，生产从配置中心读）。
var Pricing = map[string]Price{
	"qwen-plus":  {InputPerM: 0.8, OutputPerM: 2.0},
	"qwen-flash": {InputPerM: 0.3, OutputPerM: 0.6},
}

// CalcCost 按用量算钱。
func CalcCost(modelName string, in, out int, p Price) model.Cost {
	return model.Cost{
		InputTokens: in, OutputTokens: out,
		CNY: float64(in)/1e6*p.InputPerM + float64(out)/1e6*p.OutputPerM,
	}
}

// TokenBucket 简单令牌桶限流，防某个租户打爆下游。
type TokenBucket struct {
	mu       sync.Mutex
	capacity float64
	tokens   float64
	rate     float64 // tokens per second
	last     time.Time
}

func NewTokenBucket(capacity, rate float64) *TokenBucket {
	return &TokenBucket{capacity: capacity, tokens: capacity, rate: rate, last: time.Now()}
}

func (tb *TokenBucket) Allow() bool {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	now := time.Now()
	tb.tokens = min(tb.capacity, tb.tokens+now.Sub(tb.last).Seconds()*tb.rate)
	tb.last = now
	if tb.tokens < 1 {
		return false
	}
	tb.tokens--
	return true
}

// Stats 用量统计。
type Stats struct {
	mu             sync.Mutex
	Calls          int
	TotalCost      float64
	TotalInTokens  int
	TotalOutTokens int
	Budget         float64
}

func (s *Stats) Record(c model.Cost) (overBudget bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Calls++
	s.TotalCost += c.CNY
	s.TotalInTokens += c.InputTokens
	s.TotalOutTokens += c.OutputTokens
	return s.Budget > 0 && s.TotalCost > s.Budget
}

func (s *Stats) Snapshot() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return *s
}

// SemanticCache 语义缓存：命中历史相似问题时直接返回，省掉检索+LLM。
// Guard：数字/年份等关键 token 必须完全一致才允许命中，防止"2023年利润"命中"2024年利润"。
type SemanticCache struct {
	mu        sync.RWMutex
	entries   []cacheEntry
	Embedder  embed.Embedder
	Threshold float64
	TTL       time.Duration
}

type cacheEntry struct {
	query string
	vec   []float64
	guard map[string]int // 数字/年份 token 计数
	ans   model.Answer
	at    time.Time
}

func NewSemanticCache(em embed.Embedder, threshold float64, ttl time.Duration) *SemanticCache {
	return &SemanticCache{Embedder: em, Threshold: threshold, TTL: ttl}
}

func (c *SemanticCache) Get(ctx context.Context, query string) (model.Answer, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	vecs, err := c.Embedder.EmbedStrings(ctx, []string{query})
	if err != nil || len(vecs) == 0 {
		return model.Answer{}, false
	}
	qg := guardTokens(query)
	for _, e := range c.entries {
		if time.Since(e.at) > c.TTL {
			continue
		}
		if !sameGuard(qg, e.guard) {
			continue
		}
		if cos(vecs[0], e.vec) >= c.Threshold {
			return e.ans, true
		}
	}
	return model.Answer{}, false
}

func (c *SemanticCache) Put(ctx context.Context, query string, ans model.Answer) {
	vecs, err := c.Embedder.EmbedStrings(ctx, []string{query})
	if err != nil || len(vecs) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = append(c.entries, cacheEntry{
		query: query, vec: vecs[0], guard: guardTokens(query), ans: ans, at: time.Now(),
	})
}

// guardTokens 抽取数字与年份类 token——这类信息串味代价极高，必须精确比对。
func guardTokens(s string) map[string]int {
	out := map[string]int{}
	var buf []rune
	for _, r := range s {
		if r >= '0' && r <= '9' {
			buf = append(buf, r)
		} else if len(buf) > 0 {
			out[string(buf)]++
			buf = nil
		}
	}
	if len(buf) > 0 {
		out[string(buf)]++
	}
	return out
}

func sameGuard(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func cos(a, b []float64) float64 {
	var dot, na, nb float64
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		dot += a[i] * b[i]
		na += a[i] * a[i]
		nb += b[i] * b[i]
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (sqrt(na) * sqrt(nb))
}

func sqrt(x float64) float64 {
	if x <= 0 {
		return 0
	}
	z := x
	for i := 0; i < 12; i++ {
		z = (z + x/z) / 2
	}
	return z
}

func min(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

// Route 按问题长度/复杂度选模型，演示"多模型路由"。
// 简单问题走 flash 省钱，复杂问题走 plus 保效果。
func Route(question string) string {
	if len([]rune(question)) <= 12 {
		return "qwen-flash"
	}
	return "qwen-plus"
}

var _ = fmt.Sprintf
