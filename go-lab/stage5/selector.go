// stage5/selector.go — 工具白名单：按问题选择相关工具，避免全量注入。
//
// 三种实现并列，便于对比：
//   - bm25Selector  主实现：IDF 加权 + 词频饱和 + 长度归一化（对齐 stage3）
//   - bigramSelector 对照：裸 2-gram 重叠计数，零依赖零成本基线
//   - hybridSelector 示例：两路召回用 RRF 融合
package main

import (
	"context"
	"sort"
	"strings"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

type toolSelector interface {
	Select(ctx context.Context, all []tool.InvokableTool, question string) []tool.InvokableTool
}

// toolText 工具的描述文档：名字 + desc。BM25/2-gram 都基于它打分。
func toolText(info *schema.ToolInfo) string {
	return info.Name + " " + info.Desc
}

// collectTools 一次遍历拿到工具信息，避免各 selector 重复调 Info(ctx)。
func collectTools(ctx context.Context, all []tool.InvokableTool) (map[string]tool.InvokableTool, []string) {
	byName := make(map[string]tool.InvokableTool, len(all))
	names := make([]string, 0, len(all))
	for _, t := range all {
		info, err := t.Info(ctx)
		if err != nil || info == nil {
			continue
		}
		byName[info.Name] = t
		names = append(names, info.Name)
	}
	return byName, names
}

// fallbackTools 兜底：召回为空时给最小可用集，避免 Agent 无工具可用。
func fallbackTools(byName map[string]tool.InvokableTool) []tool.InvokableTool {
	out := make([]tool.InvokableTool, 0, 2)
	for _, name := range []string{"get_metric", "rag_search"} {
		if t, ok := byName[name]; ok {
			out = append(out, t)
		}
	}
	return out
}

// toolNames 取一组工具的名字，供自测/CLI 打印。
func toolNames(ctx context.Context, tools []tool.InvokableTool) []string {
	out := make([]string, 0, len(tools))
	for _, t := range tools {
		if info, err := t.Info(ctx); err == nil && info != nil {
			out = append(out, info.Name)
		}
	}
	return out
}

// namesToTools 按名字序列还原工具对象。
func namesToTools(names []string, byName map[string]tool.InvokableTool) []tool.InvokableTool {
	out := make([]tool.InvokableTool, 0, len(names))
	for _, name := range names {
		if t, ok := byName[name]; ok {
			out = append(out, t)
		}
	}
	return out
}

// ── 主实现：BM25 ──────────────────────────────────────────────

// bm25Selector 对工具描述建 BM25 索引，取 Top-K。
// 相比裸 bigram：罕见词权重高（IDF）、词频饱和、长描述不占便宜。
type bm25Selector struct {
	TopK     int
	MinScore float64
}

func (s bm25Selector) Select(ctx context.Context, all []tool.InvokableTool, question string) []tool.InvokableTool {
	byName, _ := collectTools(ctx, all)
	if len(byName) == 0 {
		return nil
	}

	docs := make([]bm25Doc, 0, len(byName))
	for name, t := range byName {
		info, err := t.Info(ctx)
		if err != nil || info == nil {
			continue
		}
		terms := bm25Tokens(toolText(info))
		docs = append(docs, bm25Doc{name: name, terms: terms, len: countTerms(terms)})
	}
	// map 遍历顺序随机，按名字排序保证同分时结果稳定。
	sortDocsByName(docs)

	hits := newBM25Index(docs).search(question, s.TopK)
	names := make([]string, 0, len(hits))
	for _, h := range hits {
		if h.Score > s.MinScore {
			names = append(names, h.Name)
		}
	}
	if len(names) == 0 {
		return fallbackTools(byName)
	}
	return namesToTools(names, byName)
}

func sortDocsByName(docs []bm25Doc) {
	for i := 1; i < len(docs); i++ {
		for j := i; j > 0 && docs[j].name < docs[j-1].name; j-- {
			docs[j], docs[j-1] = docs[j-1], docs[j]
		}
	}
}

// ── 对照实现：裸 bigram ───────────────────────────────────────

// bigramSelector 用 2-gram 重叠计数打分，零依赖零成本基线。
// 短板：所有 gram 等权（没有 IDF），常见字串会误命中。
type bigramSelector struct {
	MinHits int
}

func bigrams(s string) map[string]bool {
	rs := []rune(strings.ToLower(s))
	out := make(map[string]bool, len(rs))
	for i := 0; i+1 < len(rs); i++ {
		out[string(rs[i:i+2])] = true
	}
	return out
}

func (s bigramSelector) Select(ctx context.Context, all []tool.InvokableTool, question string) []tool.InvokableTool {
	byName, _ := collectTools(ctx, all)
	q := bigrams(question)
	min := s.MinHits
	if min <= 0 {
		min = 1
	}
	type scored struct {
		name string
		hits int
	}
	hitList := make([]scored, 0, len(all))
	for name, t := range byName {
		info, err := t.Info(ctx)
		if err != nil || info == nil {
			continue
		}
		hits := 0
		for g := range bigrams(toolText(info)) {
			if q[g] {
				hits++
			}
		}
		if hits >= min {
			hitList = append(hitList, scored{name: name, hits: hits})
		}
	}
	if len(hitList) == 0 {
		return fallbackTools(byName)
	}
	// 按命中数降序、名字升序，保证 RRF 拿到的名次稳定。
	sort.Slice(hitList, func(i, j int) bool {
		if hitList[i].hits == hitList[j].hits {
			return hitList[i].name < hitList[j].name
		}
		return hitList[i].hits > hitList[j].hits
	})
	names := make([]string, 0, len(hitList))
	for _, h := range hitList {
		names = append(names, h.name)
	}
	return namesToTools(names, byName)
}

// ── 示例：RRF 融合两路召回 ────────────────────────────────────

// hybridSelector BM25 路 + bigram 路，用 RRF 按名次融合。
// 展示"量纲不同的两路打分如何合并"，是 stage3 混合检索思路在工具选择上的复用。
type hybridSelector struct {
	BM25TopK int
	BGMinHit int
	Weights  []float64 // nil 时等权
}

func (s hybridSelector) Select(ctx context.Context, all []tool.InvokableTool, question string) []tool.InvokableTool {
	byName, _ := collectTools(ctx, all)
	if len(byName) == 0 {
		return nil
	}

	toRanked := func(in []tool.InvokableTool) []rankedTool {
		out := make([]rankedTool, 0, len(in))
		for _, t := range in {
			info, err := t.Info(ctx)
			if err != nil || info == nil {
				continue
			}
			out = append(out, rankedTool{Name: info.Name, Tool: t})
		}
		return out
	}

	bmList := toRanked(bm25Selector{TopK: s.BM25TopK}.Select(ctx, all, question))
	bgList := toRanked(bigramSelector{MinHits: s.BGMinHit}.Select(ctx, all, question))

	var fused []rankedTool
	if len(s.Weights) > 0 {
		fused = weightedRRF([][]rankedTool{bmList, bgList}, s.Weights)
	} else {
		fused = rrfFuse(bmList, bgList)
	}
	if len(fused) == 0 {
		return fallbackTools(byName)
	}
	return namesToTools(namesFromRanked(fused), byName)
}

func namesFromRanked(in []rankedTool) []string {
	out := make([]string, 0, len(in))
	for _, r := range in {
		out = append(out, r.Name)
	}
	return out
}
