// stage5/rrf.go — RRF（倒数排序融合）实现示例。
//
// 与 stage3/retrieval.go::HybridRetrieve 的公式一致：
//
//	score(item) = Σ  1 / (k + rank_i)
//	             一路召回  该路中的名次（从 1 开始）
//
// 只用名次、不用各路原始分数，因此 BM25 与 bigram 这种量纲完全不同的
// 打分也能直接相加。k=60 是原文推荐的平滑常数：让头部名次的差距变小，
// 避免某一路的第 1 名完全压制其他路。
//
// 这里给两种写法：标准 RRF（等权）和加权 RRF（可给不同召回路不同权重）。
package main

import (
	"sort"

	"github.com/cloudwego/eino/components/tool"
)

const rrfK = 60.0

// rankedTool 一路召回中的工具，切片下标即名次（从 1 开始）。
type rankedTool struct {
	Name string
	Tool tool.InvokableTool
}

type fusedTool struct {
	item  rankedTool
	score float64
}

// rrfFuse 标准 RRF：多路等权相加，按融合分降序返回。
func rrfFuse(lists ...[]rankedTool) []rankedTool {
	acc := map[string]fusedTool{}
	for _, list := range lists {
		addRanked(acc, list, 1.0)
	}
	return sortedFused(acc)
}

// weightedRRF 加权 RRF：listWeights[i] 对应 lists[i]。
// 例如语义路 0.7 / 字面路 0.3，体现"更信任哪一路"的业务判断。
func weightedRRF(lists [][]rankedTool, listWeights []float64) []rankedTool {
	acc := map[string]fusedTool{}
	for i, list := range lists {
		w := 1.0
		if i < len(listWeights) {
			w = listWeights[i]
		}
		addRanked(acc, list, w)
	}
	return sortedFused(acc)
}

func addRanked(acc map[string]fusedTool, list []rankedTool, weight float64) {
	for rank, item := range list {
		s := weight / (rrfK + float64(rank+1))
		if prev, ok := acc[item.Name]; ok {
			prev.score += s
			acc[item.Name] = prev
		} else {
			acc[item.Name] = fusedTool{item: item, score: s}
		}
	}
}

func sortedFused(acc map[string]fusedTool) []rankedTool {
	type pair struct {
		name  string
		score float64
	}
	ps := make([]pair, 0, len(acc))
	for name, v := range acc {
		ps = append(ps, pair{name: name, score: v.score})
	}
	sort.Slice(ps, func(i, j int) bool {
		if ps[i].score == ps[j].score {
			return ps[i].name < ps[j].name // 并列时按名字稳定排序
		}
		return ps[i].score > ps[j].score
	})
	out := make([]rankedTool, 0, len(ps))
	for _, p := range ps {
		out = append(out, acc[p.name].item)
	}
	return out
}
