// stage5/bm25.go — BM25 打分核心（自包含，算法对齐 stage3/retrieval.go）。
//
// 与 stage3 的差别只在打分对象：那里是文档块，这里是工具描述
// （name + desc）。参数保持一致：k1=1.5, b=0.75；中文按
// "单字 + 相邻两字"切分，英文/数字按连续串切分，不依赖分词库。
package main

import (
	"math"
	"sort"
	"strings"
	"unicode"
)

const (
	bm25K1 = 1.5
	bm25B  = 0.75
)

// bm25Tokens 中文单字 + 相邻两字组合，英文数字连续串。
// 与 stage3 的 bigrams() 完全一致，这里改名避免和 bigramSelector 的 2-gram 混淆。
func bm25Tokens(text string) map[string]int {
	out := map[string]int{}
	tokens := []string{}
	var buf []rune
	flush := func() {
		if len(buf) > 0 {
			tokens = append(tokens, string(buf))
			buf = nil
		}
	}
	for _, r := range strings.ToLower(strings.TrimSpace(text)) {
		isCJK := r >= '\u4e00' && r <= '\u9fff'
		switch {
		case isCJK:
			flush()
			tokens = append(tokens, string(r))
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			buf = append(buf, r)
		default:
			flush()
		}
	}
	flush()
	for i, t := range tokens {
		out[t]++
		if isCJKString(t) && i+1 < len(tokens) && isCJKString(tokens[i+1]) {
			out[t+tokens[i+1]]++
		}
	}
	return out
}

func isCJKString(s string) bool {
	r := []rune(s)
	return len(r) == 1 && r[0] >= '\u4e00' && r[0] <= '\u9fff'
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

type bm25Doc struct {
	name  string
	terms map[string]int
	len   int
}

type bm25Hit struct {
	Name  string
	Score float64
}

// bm25Index 预计算 IDF 与平均文档长度；工具集不变时可复用，避免每次请求重建。
type bm25Index struct {
	docs   []bm25Doc
	idf    map[string]float64
	avgLen float64
}

func newBM25Index(docs []bm25Doc) *bm25Index {
	r := &bm25Index{docs: docs, idf: map[string]float64{}}
	var total int
	df := map[string]int{}
	for _, d := range docs {
		total += d.len
		for t := range d.terms {
			df[t]++
		}
	}
	n := float64(len(docs))
	for t, freq := range df {
		r.idf[t] = math.Log(1 + (n-float64(freq)+0.5)/(float64(freq)+0.5))
	}
	if len(docs) > 0 {
		r.avgLen = float64(total) / float64(len(docs))
	}
	return r
}

// search 返回得分 > 0 的工具，按 BM25 分数降序。
func (idx *bm25Index) search(query string, k int) []bm25Hit {
	qterms := bm25Tokens(query)
	hits := make([]bm25Hit, 0, len(idx.docs))
	for _, d := range idx.docs {
		var score float64
		for q := range qterms {
			f := d.terms[q]
			if f == 0 {
				continue
			}
			denom := float64(f) + bm25K1*(1-bm25B+bm25B*float64(d.len)/maxFloat(idx.avgLen, 1))
			score += idx.idf[q] * float64(f) * (bm25K1 + 1) / denom
		}
		if score > 0 {
			hits = append(hits, bm25Hit{Name: d.name, Score: score})
		}
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if k > 0 && k < len(hits) {
		return hits[:k]
	}
	return hits
}

// countTerms 统计词频总和，作为文档长度。
func countTerms(terms map[string]int) int {
	n := 0
	for _, c := range terms {
		n += c
	}
	return n
}
