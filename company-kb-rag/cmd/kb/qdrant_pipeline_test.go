// 端到端验证：把向量库切到 Qdrant（httptest 假服务）后，完整 pipeline
// 的评估结果不变——证明 VectorSearcher 抽象没有改变检索质量，切换是透明的。
package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"companykb/internal/embed"
	"companykb/internal/gateway"
	"companykb/internal/generate"
	"companykb/internal/ingest"
	"companykb/internal/pipeline"
	"companykb/internal/retrieve"
)

// fakeQdrantHandler 是协议兼容的最小假服务，只实现 pipeline 测试会走到的端点。
type fakePoint struct {
	Score   float64         `json:"score"`
	Payload json.RawMessage `json:"payload"`
}

var fakeState = struct {
	vectors [][]float64
	payload []json.RawMessage
	exists  bool
}{}

func fakeQdrantHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	p := r.URL.Path
	switch {
	case strings.HasSuffix(p, "/points/search"):
		var req struct {
			Vector []float64 `json:"vector"`
			Limit  int       `json:"limit"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		type scored struct {
			pt  fakePoint
			dot float64
		}
		var all []scored
		for i, v := range fakeState.vectors {
			var dot float64
			for j := range req.Vector {
				dot += req.Vector[j] * v[j]
			}
			all = append(all, scored{fakePoint{Payload: fakeState.payload[i]}, dot})
		}
		sort.Slice(all, func(i, j int) bool { return all[i].dot > all[j].dot })
		out := make([]fakePoint, 0, req.Limit)
		for i, s := range all {
			if i >= req.Limit {
				break
			}
			s.pt.Score = s.dot
			out = append(out, s.pt)
		}
		write(map[string]any{"result": out})

	case strings.HasSuffix(p, "/points/count") && r.Method == http.MethodPost:
		write(map[string]any{"result": map[string]any{"count": len(fakeState.vectors)}})

	case strings.HasSuffix(p, "/points") && r.Method == http.MethodPut:
		var req struct {
			Points []struct {
				ID      int             `json:"id"`
				Vector  []float64       `json:"vector"`
				Payload json.RawMessage `json:"payload"`
			} `json:"points"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		for _, pt := range req.Points {
			for len(fakeState.vectors) <= pt.ID {
				fakeState.vectors = append(fakeState.vectors, nil)
				fakeState.payload = append(fakeState.payload, nil)
			}
			fakeState.vectors[pt.ID] = pt.Vector
			fakeState.payload[pt.ID] = pt.Payload
		}
		write(map[string]any{"result": map[string]any{"status": "ok"}})

	case strings.HasPrefix(p, "/collections/") && r.Method == http.MethodGet:
		if !fakeState.exists {
			w.WriteHeader(http.StatusNotFound)
			write(map[string]any{"error": "not found"})
			return
		}
		write(map[string]any{"result": map[string]any{"status": "green"}})

	case strings.HasPrefix(p, "/collections/") && r.Method == http.MethodPut:
		fakeState.exists = true
		write(map[string]any{"result": true})

	default:
		w.WriteHeader(http.StatusBadRequest)
		write(map[string]any{"error": "unexpected request"})
	}
}

func TestPipeline_WithQdrantBackend(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(fakeQdrantHandler))
	defer srv.Close()

	ctx := context.Background()
	docs, err := ingest.LoadDir("../../data/docs")
	if err != nil {
		t.Fatal(err)
	}
	chunks := ingest.ChunkDocs(docs, ingest.DefaultOptions())
	em := embed.NewHashEmbedder(256)

	q := retrieve.NewQdrantStore(srv.URL, "company_kb", em.Dim())
	if err := q.EnsureCollection(ctx); err != nil {
		t.Fatal(err)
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
		t.Fatal(err)
	}

	bm := retrieve.NewBM25(chunks)
	hybrid := retrieve.NewHybridRetriever(chunks, em, q, bm)
	hybrid.SetReranker(retrieve.KeywordReranker{})

	p := &pipeline.Pipeline{
		Retriever: hybrid,
		Generator: &generate.ExtractiveGenerator{MinScore: 0.03},
		Cache:     gateway.NewSemanticCache(em, 0.92, 10*time.Minute),
		TopK:      5,
	}

	correct := 0
	cases := evalCases()
	for _, c := range cases {
		ans, err := p.Answer(ctx, c.Query, "test")
		if err != nil {
			t.Errorf("%s: %v", c.Query, err)
			continue
		}
		if c.ExpectRefuse {
			if ans.Refused {
				correct++
			} else {
				t.Errorf("%s: 应拒答但回答了", c.Query)
			}
			continue
		}
		if !ans.Refused && strings.Contains(ans.Text, c.MustContain) {
			correct++
		} else {
			t.Errorf("%s: 期望含 %q, 实际 %q (拒答=%v)", c.Query, c.MustContain, ans.Text, ans.Refused)
		}
	}
	if correct != len(cases) {
		t.Fatalf("Qdrant 后端准确率 %d/%d，期望全对", correct, len(cases))
	}
	t.Logf("Qdrant 后端评估 %d/%d 通过，检索器=%s", correct, len(cases), hybrid.Name())
}
