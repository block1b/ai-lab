// Package generate 负责带引用的答案生成与拒答判定。
// 关键设计：LLM 只基于检索到的证据作答，输出必须带 chunk_id 引用；
// 证据不足时触发拒答（幻觉防控第一道闸）。
package generate

import (
	"context"
	"fmt"
	"strings"

	"companykb/internal/model"
)

// Generator 生成器接口，离线抽取式与在线 LLM 都实现它。
type Generator interface {
	Generate(ctx context.Context, query string, hits []model.Scored) (model.Answer, error)
}

const systemPrompt = `你是企业知识库助手。严格依据提供的证据回答，规则：
1. 只使用证据中的内容，不得编造、不得推测。
2. 每个关键断言后标注来源块 ID，格式 [chunk_id]。
3. 证据不足以回答时，只输出：REFUSE:<原因>。
4. 回答简洁，直接给结论，不要复述问题。`

// BuildUserPrompt 把检索证据拼成带编号的 prompt，便于模型引用。
func BuildUserPrompt(query string, hits []model.Scored) string {
	var b strings.Builder
	b.WriteString("证据：\n")
	for i, h := range hits {
		fmt.Fprintf(&b, "[%d] id=%s source=%s section=%s\n%s\n\n",
			i+1, h.Chunk.ID, h.Chunk.Source, h.Chunk.Section, h.Chunk.Text)
	}
	fmt.Fprintf(&b, "问题：%s\n", query)
	return b.String()
}

// ExtractiveGenerator 离线抽取式生成器：从证据中挑最相关的句子拼答案。
// 无 Key 环境下跑通全链路；也用作 LLM 超时/失败时的降级方案。
type ExtractiveGenerator struct {
	MinScore float64 // 低于此分数判定证据不足，触发拒答
}

func (g *ExtractiveGenerator) Generate(_ context.Context, query string, hits []model.Scored) (model.Answer, error) {
	ans := model.Answer{Question: query}
	if g.MinScore <= 0 {
		g.MinScore = 0.05
	}
	if len(hits) == 0 || hits[0].Score < g.MinScore {
		ans.Refused = true
		ans.RefuseWhy = "知识库中没有相关证据，无法可靠回答"
		ans.Text = "抱歉，知识库中没有找到可以可靠回答这个问题的依据。"
		ans.Confidence = 0
		return ans, nil
	}

	// 用实词（过滤"公司/多少/怎么"等虚词）判定相关性——虚词会造成假相关，是该拒答没拒的根源
	terms := model.ContentTerms(query)
	if len(terms) == 0 {
		ans.Refused = true
		ans.RefuseWhy = "问题不含可判定的实词"
		ans.Text = "抱歉，知识库中没有找到可以可靠回答这个问题的依据。"
		return ans, nil
	}
	// 收集所有候选句，按实词覆盖率排序后取 top——确保最关键的句子排前面
	type cand struct {
		sent  string
		cover float64
		h     model.Scored
	}
	var cands []cand
	seen := map[string]bool{}
	for _, h := range hits[:min(4, len(hits))] {
		for _, sent := range splitSentences(h.Chunk.Text) {
			key := h.Chunk.ID + "|" + sent
			if seen[key] {
				continue
			}
			seen[key] = true
			if cover := coverage(terms, sent); cover >= 0.5 {
				cands = append(cands, cand{sent: sent, cover: cover, h: h})
			}
		}
	}
	// 稳定排序：覆盖率高在前，同分保持检索顺序
	for i := 1; i < len(cands); i++ {
		for j := i; j > 0 && cands[j].cover > cands[j-1].cover; j-- {
			cands[j], cands[j-1] = cands[j-1], cands[j]
		}
	}
	var chosen []string
	for _, c := range cands[:min(3, len(cands))] {
		chosen = append(chosen, c.sent)
		ans.Citations = append(ans.Citations, model.Citation{
			ChunkID: c.h.Chunk.ID, Source: c.h.Chunk.Source, Title: c.h.Chunk.Title,
			Quote: c.sent, Score: c.h.Score,
		})
	}
	if len(chosen) == 0 {
		ans.Refused = true
		ans.RefuseWhy = "检索命中但证据实词覆盖率不足，判定为知识库未收录"
		ans.Text = "抱歉，知识库中没有找到可以可靠回答这个问题的依据。"
		ans.Confidence = hits[0].Score
		return ans, nil
	}
	ans.Text = strings.Join(chosen, "\n")
	ans.Confidence = hits[0].Score
	return ans, nil
}

// splitSentences 按中文标点切分语义单元。逗号也切——中文里"一线城市...500元，二线城市...350元"
// 是两个独立事实，必须分开才能精确命中其中一个（否则答案句选不准）。
func splitSentences(text string) []string {
	r := []rune(text)
	var out []string
	var buf []rune
	for _, ch := range r {
		if ch == '。' || ch == '；' || ch == ';' || ch == '，' || ch == ',' || ch == '\n' {
			if s := strings.TrimSpace(string(buf)); len([]rune(s)) >= 4 {
				out = append(out, s)
			}
			buf = nil
			continue
		}
		buf = append(buf, ch)
	}
	if s := strings.TrimSpace(string(buf)); len([]rune(s)) >= 4 {
		out = append(out, s)
	}
	return out
}

func coverage(terms map[string]int, text string) float64 {
	body := model.ContentTerms(text)
	hit := 0
	for t := range terms {
		if body[t] > 0 {
			hit++
		}
	}
	if len(terms) == 0 {
		return 0
	}
	return float64(hit) / float64(len(terms))
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// LLMGenerator 在线生成器：用 Eino ChatModel，强制 JSON 结构化输出。
// 由于项目核心链路离线可跑，这里用函数注入避免 package 循环依赖。
type LLMGenerator struct {
	Chat func(ctx context.Context, system, user string) (string, model.Cost, error)
}

func (g *LLMGenerator) Generate(ctx context.Context, query string, hits []model.Scored) (model.Answer, error) {
	text, cost, err := g.Chat(ctx, systemPrompt, BuildUserPrompt(query, hits))
	if err != nil {
		return model.Answer{}, err
	}
	ans := model.Answer{Question: query, Text: text, Cost: cost}
	if strings.HasPrefix(text, "REFUSE:") {
		ans.Refused = true
		ans.RefuseWhy = strings.TrimPrefix(text, "REFUSE:")
		ans.Text = "抱歉，知识库中没有找到可以可靠回答这个问题的依据。"
	}
	// 引用解析：[chunk_id] → Citation，取原文关键句做 evidence
	for _, h := range hits {
		if strings.Contains(text, "["+h.Chunk.ID+"]") {
			ans.Citations = append(ans.Citations, model.Citation{
				ChunkID: h.Chunk.ID, Source: h.Chunk.Source, Title: h.Chunk.Title,
				Quote: truncate(h.Chunk.Text, 80), Score: h.Score,
			})
		}
	}
	return ans, nil
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}
