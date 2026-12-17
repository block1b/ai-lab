package main

import (
	"context"
	"reflect"
	"testing"
)

// rrfFuse 只用名次：两路都排第一的工具应融合分最高。
func TestRRFFusePrefersTopInBothLists(t *testing.T) {
	ctx := context.Background()
	all, err := buildTools()
	if err != nil {
		t.Fatal(err)
	}
	byName, _ := collectTools(ctx, all)
	mk := func(names ...string) []rankedTool {
		out := make([]rankedTool, 0, len(names))
		for _, n := range names {
			out = append(out, rankedTool{Name: n, Tool: byName[n]})
		}
		return out
	}
	got := rrfFuse(mk("get_metric", "rag_search"), mk("get_metric", "calculate"))
	if len(got) == 0 || got[0].Name != "get_metric" {
		t.Fatalf("两路都第一的工具应排首位，实际 %v", namesFromRanked(got))
	}
}

// weightedRRF 权重改变排序：给第二路极高权重时，它的首位应反超。
func TestWeightedRRFLetsOneListDominate(t *testing.T) {
	ctx := context.Background()
	all, err := buildTools()
	if err != nil {
		t.Fatal(err)
	}
	byName, _ := collectTools(ctx, all)
	mk := func(names ...string) []rankedTool {
		out := make([]rankedTool, 0, len(names))
		for _, n := range names {
			out = append(out, rankedTool{Name: n, Tool: byName[n]})
		}
		return out
	}
	listA := mk("get_metric", "rag_search")
	listB := mk("rag_search", "calculate")
	got := weightedRRF([][]rankedTool{listA, listB}, []float64{0.1, 0.9})
	if len(got) == 0 || got[0].Name != "rag_search" {
		t.Fatalf("第二路高权重时应反超，实际 %v", namesFromRanked(got))
	}
}

func TestBM25TokensChineseBigrams(t *testing.T) {
	got := bm25Tokens("防水等级")
	for _, term := range []string{"防", "水", "防水", "水等", "等级"} {
		if got[term] == 0 {
			t.Fatalf("应切出 %q，实际 %v", term, got)
		}
	}
	if !reflect.DeepEqual(got, bm25Tokens("防水等级")) {
		t.Fatal("同输入应得到同分词")
	}
}
