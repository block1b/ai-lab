// Package pipeline 编排全链路：缓存 → 限流 → 检索 → 重排 → 生成 → 引用校验 → 成本 → 日志。
// 这是项目的门面层，MCP / CLI / HTTP 都只调用它。
package pipeline

import (
	"context"
	"fmt"
	"time"

	"companykb/internal/embed"
	"companykb/internal/gateway"
	"companykb/internal/generate"
	"companykb/internal/model"
	"companykb/internal/obs"
	"companykb/internal/retrieve"
)

// Pipeline 知识库问答流水线。
type Pipeline struct {
	Retriever retrieve.Retriever
	Generator generate.Generator
	Cache     *gateway.SemanticCache
	Bucket    *gateway.TokenBucket
	Stats     *gateway.Stats
	Logger    *obs.Logger
	Embedder  embed.Embedder
	TopK      int
	CostPrice gateway.Price
}

// Answer 处理一次问答，返回完整 Answer（含 trace）。
func (p *Pipeline) Answer(ctx context.Context, query string, threadID string) (model.Answer, error) {
	start := time.Now()
	traceID := obs.NewTraceID()
	ans := model.Answer{Question: query, TraceID: traceID}
	stage := func(name string, from time.Time) {
		ans.Stages = append(ans.Stages, model.StageStat{Stage: name, Ms: time.Since(from).Milliseconds()})
	}
	mark := time.Now()

	// 1. 限流：超限时快速失败，不打到下游模型
	if p.Bucket != nil && !p.Bucket.Allow() {
		return ans, fmt.Errorf("请求过于频繁，请稍后重试（限流）")
	}

	// 2. 语义缓存：命中直接返回（guard 保证数字/年份不串味）
	if p.Cache != nil {
		if hit, ok := p.Cache.Get(ctx, query); ok {
			hit.TraceID = traceID
			hit.LatencyMs = time.Since(start).Milliseconds()
			ans = hit
			stage("cache_hit", mark)
			p.log(ans, nil, threadID)
			return ans, nil
		}
	}
	stage("cache_lookup", mark)
	mark = time.Now()

	// 3. 检索
	k := p.TopK
	if k <= 0 {
		k = 5
	}
	hits, err := p.Retriever.Retrieve(ctx, query, k)
	if err != nil {
		return ans, fmt.Errorf("检索失败: %w", err)
	}
	stage("retrieve", mark)
	mark = time.Now()

	// 4. 生成（LLM 或降级抽取器）
	genAns, err := p.Generator.Generate(ctx, query, hits)
	if err != nil {
		return ans, fmt.Errorf("生成失败: %w", err)
	}
	ans.Text = genAns.Text
	ans.Refused = genAns.Refused
	ans.RefuseWhy = genAns.RefuseWhy
	ans.Confidence = genAns.Confidence
	ans.Citations = genAns.Citations
	stage("generate", mark)

	// 5. 引用校验：答案里的每个 chunk_id 必须真实存在于检索结果中
	ans.Citations = validateCitations(ans.Citations, hits)
	ans.Cost = genAns.Cost
	if ans.Cost.CNY == 0 {
		// 离线抽取器零成本，但为了演示成本治理，按估算 token 记账
		ans.Cost = gateway.CalcCost("qwen-flash", len(query)*2, len([]rune(ans.Text))*2, p.CostPrice)
	}
	if p.Stats != nil {
		over := p.Stats.Record(ans.Cost)
		if over {
			ans.RefuseWhy += " [预算告警: 已超出成本预算]"
		}
	}

	// 6. 写缓存（拒答结果不缓存，避免错误被放大）
	if p.Cache != nil && !ans.Refused {
		p.Cache.Put(ctx, query, ans)
	}

	ans.LatencyMs = time.Since(start).Milliseconds()
	p.log(ans, hits, threadID)
	return ans, nil
}

// validateCitations 丢弃不在检索结果中的引用，防止幻觉引用。
func validateCitations(cites []model.Citation, hits []model.Scored) []model.Citation {
	valid := map[string]model.Scored{}
	for _, h := range hits {
		valid[h.Chunk.ID] = h
	}
	out := cites[:0]
	for _, c := range cites {
		if _, ok := valid[c.ChunkID]; ok {
			out = append(out, c)
		}
	}
	return out
}

func (p *Pipeline) log(ans model.Answer, hits []model.Scored, threadID string) {
	if p.Logger == nil {
		return
	}
	_ = p.Logger.WriteTrace(model.Trace{
		TraceID:   ans.TraceID,
		Question:  obs.Redact(ans.Question),
		Answer:    ans,
		Hits:      hits,
		Timestamp: time.Now().Format(time.RFC3339),
	})
	_ = threadID // 生产可把 threadID 作为独立字段落盘做会话聚合
}

// HealthCheck 启动时自检：检索器与生成器是否就绪。
func (p *Pipeline) HealthCheck() error {
	if p.Retriever == nil {
		return fmt.Errorf("retriever 未配置")
	}
	if p.Generator == nil {
		return fmt.Errorf("generator 未配置")
	}
	return nil
}
