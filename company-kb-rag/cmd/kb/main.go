// 企业知识库 RAG 系统 CLI。
//
//	go run ./cmd/kb --demo                 离线跑通完整链路（零成本）
//	go run ./cmd/kb --ask "年假怎么算"       单次问答
//	go run ./cmd/kb --eval                 跑评估集，输出 Recall/Faithfulness/幻觉率
//	go run ./cmd/kb --serve --addr :18080  以 MCP Streamable HTTP 启动
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"companykb/internal/embed"
	"companykb/internal/gateway"
	"companykb/internal/generate"
	"companykb/internal/ingest"
	"companykb/internal/mcp"
	"companykb/internal/model"
	"companykb/internal/obs"
	"companykb/internal/pipeline"
	"companykb/internal/retrieve"
)

var (
	flagDemo     = flag.Bool("demo", false, "离线演示完整链路，零成本")
	flagAsk      = flag.String("ask", "", "单次问答")
	flagEval     = flag.Bool("eval", false, "运行评估集")
	flagServe    = flag.Bool("serve", false, "以 MCP HTTP 启动")
	flagAddr     = flag.String("addr", "127.0.0.1:18080", "MCP 监听地址")
	flagDocDir   = flag.String("docs", "data/docs", "语料目录")
	flagVector   = flag.String("vector", "memory", "向量库: memory(默认,离线) | qdrant(需先启动服务)")
	flagQURL     = flag.String("qdrant-url", "http://192.168.1.4:6333", "Qdrant 服务地址")
	flagQColl    = flag.String("qdrant-collection", "company_kb", "Qdrant 集合名")
	flagQRebuild = flag.Bool("qdrant-rebuild", false, "强制重建 Qdrant 集合（清空后重新灌入）")
)

func main() {
	flag.Parse()
	ctx := context.Background()

	p, cleanup := buildPipeline(ctx)
	defer cleanup()
	if err := p.HealthCheck(); err != nil {
		fmt.Fprintln(os.Stderr, "初始化失败:", err)
		os.Exit(1)
	}

	switch {
	case *flagDemo:
		runDemo(ctx, p)
	case *flagEval:
		runEval(ctx, p)
	case *flagServe:
		if err := mcp.Serve(p, *flagAddr, "/mcp"); err != nil {
			fmt.Fprintln(os.Stderr, "MCP Server 退出:", err)
			os.Exit(1)
		}
	case *flagAsk != "":
		ans, err := p.Answer(ctx, *flagAsk, "cli")
		if err != nil {
			fmt.Fprintln(os.Stderr, "问答失败:", err)
			os.Exit(1)
		}
		printAnswer(ans)
	default:
		fmt.Println("用法: go run ./cmd/kb --demo | --ask \"问题\" | --eval | --serve [--vector memory|qdrant]")
		fmt.Println("向量库: 默认 memory(离线零依赖)；--vector qdrant 需先起服务: docker run -p 6333:6333 qdrant/qdrant")
	}
}

// buildPipeline 组装全链路：哈希向量 + 混合检索 + 重排 + 抽取式生成器。
// --vector memory 用进程内向量库（默认，零依赖）；--vector qdrant 走 REST 接远程向量库。
// 两者实现同一 VectorSearcher 接口，下面的检索/生成/护栏代码完全不用改。
func buildPipeline(ctx context.Context) (*pipeline.Pipeline, func()) {
	docs, err := ingest.LoadDir(*flagDocDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "加载语料失败:", err)
		os.Exit(1)
	}
	chunks := ingest.ChunkDocs(docs, ingest.DefaultOptions())

	em := embed.NewHashEmbedder(256)
	var vs retrieve.VectorSearcher
	switch *flagVector {
	case "memory":
		mem, err := retrieve.BuildVectorStore(ctx, chunks, em)
		if err != nil {
			fmt.Fprintln(os.Stderr, "建内存向量库失败:", err)
			os.Exit(1)
		}
		vs = mem
	case "qdrant":
		q := retrieve.NewQdrantStore(*flagQURL, *flagQColl, em.Dim())
		if err := setupQdrant(ctx, q, chunks, em); err != nil {
			fmt.Fprintln(os.Stderr, "Qdrant 初始化失败:", err)
			os.Exit(1)
		}
		vs = q
	default:
		fmt.Fprintf(os.Stderr, "未知 --vector=%q，可选 memory | qdrant\n", *flagVector)
		os.Exit(1)
	}
	fmt.Printf("[向量库] %s | 已载入 %d 块\n", vs.Name(), len(chunks))

	bm := retrieve.NewBM25(chunks)
	hybrid := retrieve.NewHybridRetriever(chunks, em, vs, bm)
	hybrid.SetReranker(retrieve.KeywordReranker{})

	gen := &generate.ExtractiveGenerator{MinScore: 0.03}
	logger, err := obs.NewLogger("data/trace.jsonl")
	if err != nil {
		fmt.Fprintln(os.Stderr, "日志初始化失败:", err)
		os.Exit(1)
	}

	p := &pipeline.Pipeline{
		Retriever: hybrid,
		Generator: gen,
		Cache:     gateway.NewSemanticCache(em, 0.92, 10*time.Minute),
		Bucket:    gateway.NewTokenBucket(50, 10),
		Stats:     &gateway.Stats{Budget: 100},
		Logger:    logger,
		Embedder:  em,
		TopK:      5,
		CostPrice: gateway.Pricing["qwen-flash"],
	}
	return p, func() { _ = logger.Close() }
}

// setupQdrant 建集合并灌入当前语料。幂等：集合已存在且未指定 --qdrant-rebuild 时
// 直接复用，避免每次启动都重新向量化。生产环境这里应换成增量同步+版本水位。
func setupQdrant(ctx context.Context, q *retrieve.QdrantStore, chunks []model.Chunk, em embed.Embedder) error {
	if *flagQRebuild {
		// 集合不存在时 DELETE 会 404，忽略即可。
		_ = q.DeleteCollection(ctx)
	}
	if err := q.EnsureCollection(ctx); err != nil {
		return err
	}

	// 灌数据前先看集合里有没有点：已有数据就跳过，保证重启快且支持外部写入的数据。
	n, err := q.Count(ctx)
	if err != nil {
		return err
	}
	if n > 0 && !*flagQRebuild {
		fmt.Printf("[Qdrant] 集合 %q 已有 %d 个点，跳过灌库（要重建加 --qdrant-rebuild）\n", *flagQColl, n)
		return nil
	}

	texts := make([]string, len(chunks))
	for i, c := range chunks {
		texts[i] = c.Text
	}
	vecs, err := em.EmbedStrings(ctx, texts)
	if err != nil {
		return fmt.Errorf("向量化失败: %w", err)
	}
	// 分批写入，避免单次请求体过大（真实 embedding 1024 维 × 上千块尤其明显）。
	const batch = 64
	for start := 0; start < len(chunks); start += batch {
		end := start + batch
		if end > len(chunks) {
			end = len(chunks)
		}
		if err := q.Upsert(ctx, chunks[start:end], vecs[start:end]); err != nil {
			return err
		}
	}
	fmt.Printf("[Qdrant] 已灌入 %d 个点到集合 %q\n", len(chunks), *flagQColl)
	return nil
}

func runDemo(ctx context.Context, p *pipeline.Pipeline) {
	questions := []string{
		"一线城市出差住宿标准是多少？",
		"年假按司龄怎么计算？",
		"整机保修几年？",
		"API 默认限流是多少 QPS？",
		"公司的注册资本是多少？", // 知识库里没有 → 应触发拒答
	}
	fmt.Printf("载入 %d 篇文档，开始演示\n\n", countDocs())
	for _, q := range questions {
		ans, err := p.Answer(ctx, q, "demo")
		if err != nil {
			fmt.Printf("Q: %s\n  错误: %v\n\n", q, err)
			continue
		}
		printAnswer(ans)
	}
	summary, err := obs.Aggregate("data/trace.jsonl")
	if err == nil {
		fmt.Printf("\n=== 可观测汇总 ===\n查询数 %d | 拒答 %d | 平均延迟 %.1fms | P95 %dms | 累计成本 ¥%.6f\n",
			summary.TotalQueries, summary.Refused, summary.AvgLatencyMs, summary.P95LatencyMs, summary.TotalCostCNY)
	}
}

func countDocs() int {
	entries, err := os.ReadDir(*flagDocDir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".md") {
			n++
		}
	}
	return n
}

func printAnswer(a model.Answer) {
	status := "正常"
	if a.Refused {
		status = "拒答(" + a.RefuseWhy + ")"
	}
	fmt.Printf("Q: %s\nA: %s\n状态: %s | 引用 %d 条 | 置信度 %.3f | 耗时 %dms | 成本 ¥%.6f\n",
		a.Question, a.Text, status, len(a.Citations), a.Confidence, a.LatencyMs, a.Cost.CNY)
	for _, c := range a.Citations {
		fmt.Printf("   - [%s] %s: %s\n", c.ChunkID, c.Source, truncate(c.Quote, 50))
	}
	fmt.Println()
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}

// ---- 评估集 ----

type evalCase struct {
	Query        string
	MustContain  string // 答案必须包含的关键词
	ExpectRefuse bool
}

func evalCases() []evalCase {
	return []evalCase{
		{"一线城市住宿上限多少元", "500", false},
		{"每晚不超过250元的城市是哪些", "城市", false},
		{"出差结束后多少天内提交报销单", "30", false},
		{"入职满一年享几天年假", "5", false},
		{"整机保修几年", "2", false},
		{"API默认QPS限流", "100", false},
		{"公司的注册资本是多少钱", "", true}, // 知识库未收录 → 应拒答
		{"远程办公每周可申请几天", "1", false},
	}
}

func runEval(ctx context.Context, p *pipeline.Pipeline) {
	cases := evalCases()
	correct, refusedOK, hallucinated := 0, 0, 0
	for _, c := range cases {
		ans, err := p.Answer(ctx, c.Query, "eval")
		if err != nil {
			fmt.Printf("[ERR ] %s -> %v\n", c.Query, err)
			continue
		}
		hit := !ans.Refused && strings.Contains(ans.Text, c.MustContain)
		if c.ExpectRefuse {
			if ans.Refused {
				refusedOK++
				correct++
			} else {
				hallucinated++
				fmt.Printf("[FAIL] %s -> 应拒答但回答了: %s\n", c.Query, truncate(ans.Text, 60))
			}
			continue
		}
		if hit {
			correct++
		} else {
			fmt.Printf("[FAIL] %s -> 期望含 %q, 实际: %s (拒答=%v)\n",
				c.Query, c.MustContain, truncate(ans.Text, 60), ans.Refused)
		}
	}
	n := len(cases)
	fmt.Printf("\n=== 评估结果 ===\n")
	fmt.Printf("准确率: %d/%d = %.1f%%\n", correct, n, float64(correct)/float64(n)*100)
	fmt.Printf("拒答判定正确: %d/%d\n", refusedOK, 1)
	fmt.Printf("幻觉(该拒未拒): %d\n", hallucinated)
}
