package main

import (
	"context"
	"testing"
)

func TestBM25SelectorPicksRelevantTools(t *testing.T) {
	ctx := context.Background()
	all, err := buildTools()
	if err != nil {
		t.Fatal(err)
	}
	got := toolNames(ctx, bm25Selector{TopK: 3}.Select(ctx, all, "分析2024年营收增长率"))
	if len(got) == 0 || !hasAny(got, "growth_rate", "get_metric") {
		t.Fatalf("BM25 应召回增长/指标工具，实际 %v", got)
	}
}

func TestBM25VsBigramComparison(t *testing.T) {
	ctx := context.Background()
	all, err := buildTools()
	if err != nil {
		t.Fatal(err)
	}
	q := "净利润和海外收入占比"
	bm := toolNames(ctx, bm25Selector{TopK: 2}.Select(ctx, all, q))
	bg := toolNames(ctx, bigramSelector{MinHits: 1}.Select(ctx, all, q))
	// 字面检索依赖工具描述的措辞：get_metric 描述里是英文 net_profit，
	// 中文"净利润"匹配不上，反而 calculate 描述含"利润率"被召回。
	// 这里只断言两路都有结果，具体差异用日志展示供对比。
	if len(bm) == 0 || len(bg) == 0 {
		t.Fatalf("两路都应召回: BM25=%v bigram=%v", bm, bg)
	}
	t.Logf("问题=%q\n  BM25 Top2=%v\n  bigram=%v", q, bm, bg)
}

func TestHybridSelectorRRF(t *testing.T) {
	ctx := context.Background()
	all, err := buildTools()
	if err != nil {
		t.Fatal(err)
	}
	got := toolNames(ctx, hybridSelector{BM25TopK: 3}.Select(ctx, all, "毛利率是多少"))
	if len(got) == 0 {
		t.Fatal("RRF 融合结果不应为空")
	}
	t.Logf("RRF 融合结果=%v", got)
}

func hasAny(list []string, targets ...string) bool {
	for _, x := range list {
		for _, y := range targets {
			if x == y {
				return true
			}
		}
	}
	return false
}
