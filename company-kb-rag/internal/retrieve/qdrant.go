// Package retrieve 的 Qdrant 实现：纯 net/http 调用 Qdrant REST API，不引外部 SDK。
//
// 为什么不用官方 SDK：教学项目要能讲清每一步在干什么，REST 请求体就是协议本身；
// 且减少依赖后，无网络环境也能编译。生产环境可替换成 qdrant-go-client，接口不变。
//
// 用到的 Qdrant v1 REST 端点：
//
//	PUT  /collections/{c}                  创建集合
//	PUT  /collections/{c}/points?wait=true 批量 upsert
//	POST /collections/{c}/points/count     统计点数（Qdrant 1.x 起只接受 POST）
//	POST /collections/{c}/points/search    向量检索
//	GET  /collections/{c}                  集合自检
package retrieve

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"companykb/internal/model"
)

// QdrantStore 通过 REST 访问 Qdrant，实现 VectorSearcher。
type QdrantStore struct {
	BaseURL    string // 如 http://127.0.0.1:6333
	Collection string
	dimSize    int
	client     *http.Client
}

var _ VectorSearcher = (*QdrantStore)(nil)

// qdrantPayload 存进 point 的 payload，检索回来后原样还原成 Chunk。
// 这样向量库里既有向量也有原文，不需要再查一次数据库。
type qdrantPayload struct {
	ChunkID string `json:"chunk_id"`
	Source  string `json:"source"`
	Title   string `json:"title"`
	Text    string `json:"text"`
	Start   int    `json:"start"`
	End     int    `json:"end"`
	Section string `json:"section"`
}

func NewQdrantStore(baseURL, collection string, dim int) *QdrantStore {
	return &QdrantStore{
		BaseURL:    strings.TrimRight(baseURL, "/"),
		Collection: collection,
		dimSize:    dim,
		client:     &http.Client{Timeout: 15 * time.Second},
	}
}

func (q *QdrantStore) Dim() int     { return q.dimSize }
func (q *QdrantStore) Name() string { return "qdrant" }

// EnsureCollection 建集合（幂等：已存在则跳过）。distance=Cosine 与本项目的归一化向量配套。
func (q *QdrantStore) EnsureCollection(ctx context.Context) error {
	body := map[string]any{
		"vectors": map[string]any{
			"size":     q.dimSize,
			"distance": "Cosine",
		},
	}
	var out map[string]any
	// PUT 已存在的集合会返回 200 且 result=false；Qdrant 允许幂等覆盖配置，
	// 但为保留已有数据，先 GET 判断存在性。
	code, raw, err := q.do(ctx, http.MethodGet, "/collections/"+url.PathEscape(q.Collection), nil)
	if err != nil {
		return fmt.Errorf("Qdrant 自检失败: %w（请确认已启动: docker run -p 6333:6333 qdrant/qdrant）", err)
	}
	if code == http.StatusOK {
		return nil
	}
	if code != http.StatusNotFound {
		return fmt.Errorf("Qdrant 自检返回 %d: %s", code, strings.TrimSpace(string(raw)))
	}
	code, raw, err = q.do(ctx, http.MethodPut, "/collections/"+url.PathEscape(q.Collection), body)
	if err != nil {
		return err
	}
	if code < 200 || code >= 300 {
		return fmt.Errorf("创建集合失败 %d: %s", code, strings.TrimSpace(string(raw)))
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return fmt.Errorf("解析建集合响应失败: %w", err)
	}
	return nil
}

// DeleteCollection 删集合，用于 --qdrant-rebuild 重建索引。
func (q *QdrantStore) DeleteCollection(ctx context.Context) error {
	code, raw, err := q.do(ctx, http.MethodDelete, "/collections/"+url.PathEscape(q.Collection), nil)
	if err != nil {
		return err
	}
	if code < 200 || code >= 300 {
		return fmt.Errorf("删除集合失败 %d: %s", code, strings.TrimSpace(string(raw)))
	}
	return nil
}

// Upsert 批量写入向量与 payload。Qdrant point id 必须是无符号整数，这里用块序号。
func (q *QdrantStore) Upsert(ctx context.Context, chunks []model.Chunk, vectors [][]float64) error {
	if len(chunks) != len(vectors) {
		return fmt.Errorf("chunks/vectors 数量不一致: %d vs %d", len(chunks), len(vectors))
	}
	points := make([]map[string]any, 0, len(chunks))
	for i, c := range chunks {
		if len(vectors[i]) != q.dimSize {
			return fmt.Errorf("第 %d 块向量维度 %d != 集合维度 %d", i, len(vectors[i]), q.dimSize)
		}
		points = append(points, map[string]any{
			"id":     i,
			"vector": vectors[i],
			"payload": qdrantPayload{
				ChunkID: c.ID, Source: c.Source, Title: c.Title,
				Text: c.Text, Start: c.Start, End: c.End, Section: c.Section,
			},
		})
	}
	code, raw, err := q.do(ctx, http.MethodPut,
		"/collections/"+url.PathEscape(q.Collection)+"/points?wait=true",
		map[string]any{"points": points})
	if err != nil {
		return err
	}
	if code < 200 || code >= 300 {
		return fmt.Errorf("upsert 失败 %d: %s", code, strings.TrimSpace(string(raw)))
	}
	return nil
}

// Count 返回集合内的点数，用于启动时判断是否需要灌库。
// Qdrant 1.x 的 count 端点只接受 POST（GET /points/count 会被当成按 ID 取 point）。
// exact=true 让统计精确——灌库判断必须准确，近似计数会导致漏灌或重复灌。
func (q *QdrantStore) Count(ctx context.Context) (int, error) {
	code, raw, err := q.do(ctx, http.MethodPost,
		"/collections/"+url.PathEscape(q.Collection)+"/points/count",
		map[string]any{"exact": true})
	if err != nil {
		return 0, err
	}
	if code != http.StatusOK {
		return 0, fmt.Errorf("count 失败 %d: %s", code, strings.TrimSpace(string(raw)))
	}
	var resp struct {
		Result struct {
			Count int `json:"count"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return 0, fmt.Errorf("解析 count 响应失败: %w", err)
	}
	return resp.Result.Count, nil
}

// Search 用 Qdrant 的 Cosine 相似度召回，with_payload=true 一次拿回原文。
func (q *QdrantStore) Search(ctx context.Context, queryVec []float64, k int) ([]model.Scored, error) {
	if len(queryVec) != q.dimSize {
		return nil, fmt.Errorf("query 维度 %d != 集合维度 %d", len(queryVec), q.dimSize)
	}
	body := map[string]any{
		"vector":       queryVec,
		"limit":        k,
		"with_payload": true,
		"with_vector":  false,
	}
	code, raw, err := q.do(ctx, http.MethodPost,
		"/collections/"+url.PathEscape(q.Collection)+"/points/search", body)
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("Qdrant search 失败 %d: %s", code, strings.TrimSpace(string(raw)))
	}
	var resp struct {
		Result []struct {
			Score   float64       `json:"score"`
			Payload qdrantPayload `json:"payload"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("解析 Qdrant 响应失败: %w", err)
	}
	out := make([]model.Scored, 0, len(resp.Result))
	for _, p := range resp.Result {
		out = append(out, model.Scored{
			Score: p.Score,
			Chunk: model.Chunk{
				ID: p.Payload.ChunkID, Source: p.Payload.Source, Title: p.Payload.Title,
				Text: p.Payload.Text, Start: p.Payload.Start, End: p.Payload.End,
				Section: p.Payload.Section,
			},
		})
	}
	return out, nil
}

// do 统一发请求，带 JSON 头与超时 context，错误体原样返回便于定位。
func (q *QdrantStore) do(ctx context.Context, method, path string, body any) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, fmt.Errorf("序列化请求失败: %w", err)
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, q.BaseURL+path, reader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := q.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	return resp.StatusCode, raw, err
}
