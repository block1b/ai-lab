// Qdrant 集成测试：用 httptest 模拟 Qdrant REST 协议，验证建集合/upsert/count/search
// 全链路。这样无需 Docker 或真实 Qdrant 就能证明客户端实现正确、接口切换成立。
package retrieve

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"companykb/internal/embed"
	"companykb/internal/model"
)

// fakeQdrant 只实现本项目用到的 5 个端点，内存存储，Cosine 距离按向量点积算。
type fakeQdrant struct {
	vectors [][]float64
	payload []qdrantPayload
	exists  bool
}

func (f *fakeQdrant) handler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch {
	case strings.HasSuffix(r.URL.Path, "/points/search") && r.Method == http.MethodPost:
		var req struct {
			Vector []float64 `json:"vector"`
			Limit  int       `json:"limit"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		type hit struct {
			ID      int           `json:"id"`
			Score   float64       `json:"score"`
			Payload qdrantPayload `json:"payload"`
		}
		var hits []hit
		for i, v := range f.vectors {
			var dot float64
			for j := range req.Vector {
				dot += req.Vector[j] * v[j]
			}
			hits = append(hits, hit{ID: i, Score: dot, Payload: f.payload[i]})
		}
		sort.Slice(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
		if len(hits) > req.Limit {
			hits = hits[:req.Limit]
		}
		write(map[string]any{"result": hits})

	case strings.HasSuffix(r.URL.Path, "/points/count") && r.Method == http.MethodPost:
		write(map[string]any{"result": map[string]any{"count": len(f.vectors)}})

	case strings.HasSuffix(r.URL.Path, "/points") && r.Method == http.MethodPut:
		var req struct {
			Points []struct {
				ID      int           `json:"id"`
				Vector  []float64     `json:"vector"`
				Payload qdrantPayload `json:"payload"`
			} `json:"points"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		for _, p := range req.Points {
			for len(f.vectors) <= p.ID {
				f.vectors = append(f.vectors, nil)
				f.payload = append(f.payload, qdrantPayload{})
			}
			f.vectors[p.ID] = p.Vector
			f.payload[p.ID] = p.Payload
		}
		write(map[string]any{"result": map[string]any{"status": "ok"}})

	case strings.HasPrefix(r.URL.Path, "/collections/") && r.Method == http.MethodGet:
		if !f.exists {
			w.WriteHeader(http.StatusNotFound)
			write(map[string]any{"error": "not found"})
			return
		}
		write(map[string]any{"result": map[string]any{"status": "green"}})

	case strings.HasPrefix(r.URL.Path, "/collections/") && r.Method == http.MethodPut:
		f.exists = true
		write(map[string]any{"result": true})

	case strings.HasPrefix(r.URL.Path, "/collections/") && r.Method == http.MethodDelete:
		f.exists = false
		f.vectors = nil
		f.payload = nil
		write(map[string]any{"result": true})

	default:
		w.WriteHeader(http.StatusBadRequest)
		write(map[string]any{"error": fmt.Sprintf("unexpected %s %s", r.Method, r.URL.Path)})
	}
}

func TestQdrantStore_EndToEnd(t *testing.T) {
	fake := &fakeQdrant{}
	srv := httptest.NewServer(http.HandlerFunc(fake.handler))
	defer srv.Close()

	ctx := context.Background()
	em := embed.NewHashEmbedder(64)
	q := NewQdrantStore(srv.URL, "company_kb", em.Dim())

	// 1. 建集合
	if err := q.EnsureCollection(ctx); err != nil {
		t.Fatalf("EnsureCollection: %v", err)
	}
	if !fake.exists {
		t.Fatal("集合应已创建")
	}
	// 幂等：再次调用不报错
	if err := q.EnsureCollection(ctx); err != nil {
		t.Fatalf("EnsureCollection 二次调用: %v", err)
	}

	// 2. Count=0 → 灌库
	if n, err := q.Count(ctx); err != nil || n != 0 {
		t.Fatalf("初始 count = %d, err = %v", n, err)
	}
	chunks := []model.Chunk{
		{ID: "a.md#0", Source: "a.md", Title: "差旅", Text: "一线城市住宿上限 500 元", Section: "差旅"},
		{ID: "b.md#0", Source: "b.md", Title: "年假", Text: "入职满一年 5 天年假", Section: "假期"},
	}
	texts := make([]string, len(chunks))
	for i, c := range chunks {
		texts[i] = c.Text
	}
	vecs, err := em.EmbedStrings(ctx, texts)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Upsert(ctx, chunks, vecs); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if n, err := q.Count(ctx); err != nil || n != 2 {
		t.Fatalf("灌库后 count = %d, err = %v", n, err)
	}

	// 3. 检索：验证 interface 方法与分数/payload 还原
	qvec, _ := em.EmbedStrings(ctx, []string{"一线城市住宿上限"})
	hits, err := q.Search(ctx, qvec[0], 2)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("期望 2 条，实际 %d", len(hits))
	}
	if math.IsNaN(hits[0].Score) || hits[0].Score <= 0 {
		t.Fatalf("score 异常: %v", hits[0].Score)
	}
	if hits[0].Chunk.ID == "" || hits[0].Chunk.Text == "" {
		t.Fatalf("payload 未还原: %+v", hits[0].Chunk)
	}
	if q.Name() != "qdrant" || q.Dim() != em.Dim() {
		t.Fatalf("Name/Dim 不符: %s / %d", q.Name(), q.Dim())
	}

	// 4. 通过 VectorSearcher 接口调用（验证解耦成立）
	var searcher VectorSearcher = q
	ifaceHits, err := searcher.Search(ctx, qvec[0], 1)
	if err != nil || len(ifaceHits) != 1 {
		t.Fatalf("接口调用失败: %d 条, err=%v", len(ifaceHits), err)
	}

	// 5. 维度校验必须拦截
	_, err = q.Search(ctx, []float64{1, 2, 3}, 1)
	if err == nil {
		t.Fatal("维度不匹配应报错")
	}

	// 6. DeleteCollection 幂等重建
	if err := q.DeleteCollection(ctx); err != nil {
		t.Fatalf("DeleteCollection: %v", err)
	}
	if err := q.EnsureCollection(ctx); err != nil {
		t.Fatalf("重建: %v", err)
	}
}

func TestQdrantStore_ConnectionError(t *testing.T) {
	// 关不掉的端口，确保连接失败时能给出可操作的提示
	q := NewQdrantStore("http://127.0.0.1:1", "c", 64)
	err := q.EnsureCollection(context.Background())
	if err == nil {
		t.Fatal("连接失败应报错")
	}
	if !strings.Contains(err.Error(), "docker run") {
		t.Fatalf("错误应包含启动提示，实际: %v", err)
	}
}
