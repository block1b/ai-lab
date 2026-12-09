// Package retrieve 实现检索层：向量召回 + BM25 召回 + RRF 融合 + 重排。
// 设计一个检索器接口，业务层只依赖接口，便于替换真实向量库（Milvus/Qdrant）。
package retrieve

import (
	"context"
	"fmt"
	"math"
	"sort"

	"companykb/internal/embed"
	"companykb/internal/model"
)

// Retriever 检索器接口。
type Retriever interface {
	Retrieve(ctx context.Context, query string, k int) ([]model.Scored, error)
	Name() string
}

// VectorSearcher 向量召回抽象。内存库与 Qdrant/其他向量库都实现它，
// 这样 HybridRetriever 只依赖接口，切换存储不改检索逻辑。
type VectorSearcher interface {
	// Search 按查询向量召回 Top-K，返回带分数的块（Chunk 需完整，供 RRF 溯源）。
	Search(ctx context.Context, queryVec []float64, k int) ([]model.Scored, error)
	// Dim 索引向量维度，用于查询前的维度校验。
	Dim() int
	// Name 实现名，可观测用（hybrid / memory / qdrant）。
	Name() string
}

// VectorStore 内存向量库。raw 与 Items 下标一一对应。
var _ VectorSearcher = (*VectorStore)(nil)

type VectorStore struct {
	Embedder embed.Embedder
	Items    []model.Scored
	raw      [][]float64
	dimSize  int
}

func (v *VectorStore) Search(_ context.Context, queryVec []float64, k int) ([]model.Scored, error) {
	return cosineTopK(queryVec, v.Items, v.raw, k), nil
}

func (v *VectorStore) Dim() int     { return v.dimSize }
func (v *VectorStore) Name() string { return "memory" }

// BuildVectorStore 批量向量化建库，含维度校验（防止模型切换导致静默错误）。
func BuildVectorStore(ctx context.Context, chunks []model.Chunk, em embed.Embedder) (*VectorStore, error) {
	texts := make([]string, len(chunks))
	for i, c := range chunks {
		texts[i] = c.Text
	}
	vecs, err := em.EmbedStrings(ctx, texts)
	if err != nil {
		return nil, err
	}
	vs := &VectorStore{Embedder: em, dimSize: em.Dim()}
	for i, v := range vecs {
		if len(v) != vs.dimSize {
			return nil, fmt.Errorf("第 %d 块向量维度 %d != %d", i, len(v), vs.dimSize)
		}
		vs.Items = append(vs.Items, model.Scored{Chunk: chunks[i]})
		vs.raw = append(vs.raw, v)
	}
	return vs, nil
}

// BM25 纯 Go 实现，用 model.Bigrams 做中文分词。
type BM25 struct {
	docs   []bm25Doc
	idf    map[string]float64
	avgLen float64
	k1, b  float64
}

type bm25Doc struct {
	id    string
	terms map[string]int
	len   int
}

func NewBM25(chunks []model.Chunk) *BM25 {
	r := &BM25{k1: 1.5, b: 0.75, idf: map[string]float64{}}
	df := map[string]int{}
	var total int
	for _, c := range chunks {
		terms := model.Bigrams(c.Text)
		l := 0
		for _, n := range terms {
			l += n
		}
		r.docs = append(r.docs, bm25Doc{id: c.ID, terms: terms, len: l})
		total += l
		for t := range terms {
			df[t]++
		}
	}
	n := float64(len(chunks))
	for t, f := range df {
		r.idf[t] = math.Log(1 + (n-float64(f)+0.5)/(float64(f)+0.5))
	}
	if len(chunks) > 0 {
		r.avgLen = float64(total) / float64(len(chunks))
	}
	return r
}

func (r *BM25) search(query string, k int) []model.Scored {
	qterms := model.Bigrams(query)
	var out []model.Scored
	for _, d := range r.docs {
		var score float64
		for q := range qterms {
			f := d.terms[q]
			if f == 0 {
				continue
			}
			denom := float64(f) + r.k1*(1-r.b+r.b*float64(d.len)/math.Max(r.avgLen, 1))
			score += r.idf[q] * float64(f) * (r.k1 + 1) / denom
		}
		if score > 0 {
			out = append(out, model.Scored{Score: score, Chunk: model.Chunk{ID: d.id}})
		}
	}
	return model.TopN(out, k)
}

// HybridRetriever 混合检索：两路召回 → RRF 融合 → 重排。
// chunkByID 用于把 BM25 的纯 ID 结果还原成完整 Chunk。
type HybridRetriever struct {
	chunks   []model.Chunk
	byID     map[string]model.Chunk
	Embedder embed.Embedder
	Vector   VectorSearcher
	BM25     *BM25
	Reranker Reranker
	RRFF     float64
}

func NewHybridRetriever(chunks []model.Chunk, em embed.Embedder, vs VectorSearcher, bm *BM25) *HybridRetriever {
	h := &HybridRetriever{
		chunks:   chunks,
		byID:     make(map[string]model.Chunk, len(chunks)),
		Embedder: em,
		Vector:   vs,
		BM25:     bm,
		RRFF:     60,
	}
	for _, c := range chunks {
		h.byID[c.ID] = c
	}
	return h
}

func (h *HybridRetriever) SetReranker(r Reranker) { h.Reranker = r }
func (h *HybridRetriever) Name() string {
	return "hybrid-rrf+" + h.Vector.Name()
}

func (h *HybridRetriever) Retrieve(ctx context.Context, query string, k int) ([]model.Scored, error) {
	if k <= 0 {
		k = 5
	}
	qvecs, err := h.Embedder.EmbedStrings(ctx, []string{query})
	if err != nil || len(qvecs) == 0 {
		return nil, fmt.Errorf("query 向量化失败: %v", err)
	}
	if len(qvecs[0]) != h.Vector.Dim() {
		return nil, fmt.Errorf("query 向量维度 %d != 索引维度 %d", len(qvecs[0]), h.Vector.Dim())
	}
	vecHits, err := h.Vector.Search(ctx, qvecs[0], k*3)
	if err != nil {
		return nil, fmt.Errorf("向量召回失败: %w", err)
	}
	bmHits := h.BM25.search(query, k*3)
	// BM25 结果补回完整 Chunk，否则 RRF 融合后无法溯源
	for i := range bmHits {
		if c, ok := h.byID[bmHits[i].Chunk.ID]; ok {
			bmHits[i].Chunk = c
		}
	}

	fused := RRF([]model.ScoredList{{Items: vecHits}, {Items: bmHits}}, h.RRFF)
	if h.Reranker != nil {
		fused, err = h.Reranker.Rerank(ctx, query, fused)
		if err != nil {
			return nil, err
		}
	}
	return model.TopN(fused, k), nil
}

// RRF 倒数排序融合：同一块被多路命中，分数累加。
func RRF(lists []model.ScoredList, k float64) []model.Scored {
	if k <= 0 {
		k = 60
	}
	fused := map[string]model.Scored{}
	add := func(list []model.Scored) {
		for rank, it := range list {
			s := 1.0 / (k + float64(rank+1))
			if prev, ok := fused[it.Chunk.ID]; ok {
				prev.Score += s
				fused[it.Chunk.ID] = prev
			} else {
				it.Score = s
				fused[it.Chunk.ID] = it
			}
		}
	}
	for _, l := range lists {
		add(l.Items)
	}
	out := make([]model.Scored, 0, len(fused))
	for _, v := range fused {
		out = append(out, v)
	}
	return model.TopN(out, len(out))
}

// Reranker 重排接口。
type Reranker interface {
	Rerank(ctx context.Context, query string, in []model.Scored) ([]model.Scored, error)
}

// KeywordReranker 规则重排：查询词覆盖度加权，零成本、可解释，作为 LLM 重排的降级方案。
type KeywordReranker struct{}

func (KeywordReranker) Rerank(_ context.Context, query string, in []model.Scored) ([]model.Scored, error) {
	terms := model.Bigrams(query)
	for i := range in {
		c := in[i].Chunk
		body := model.Bigrams(c.Text)
		title := model.Bigrams(c.Title + " " + c.Section)
		coverage := 0.0
		for t := range terms {
			if body[t] > 0 {
				coverage += 0.6
			}
			if title[t] > 0 {
				coverage += 0.4
			}
		}
		n := math.Max(1, float64(len(terms)))
		in[i].Score = in[i].Score*0.5 + (coverage/n)*0.5
	}
	return model.TopN(in, len(in)), nil
}

func cosineTopK(q []float64, items []model.Scored, raw [][]float64, k int) []model.Scored {
	var scored []model.Scored
	for i, item := range items {
		scored = append(scored, model.Scored{Chunk: item.Chunk, Score: cosine(q, raw[i])})
	}
	return model.TopN(scored, k)
}

func cosine(a, b []float64) float64 {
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
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

// unusedSortGuard 保持 sort 依赖（TopN 内部已用，此处占位避免某些构建标签下告警）。
var _ = sort.Float64s
