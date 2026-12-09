package model

import (
	"sort"
	"strings"
	"unicode"
)

// ScoredList 一路检索结果的包装，供 RRF 融合遍历。
type ScoredList struct{ Items []Scored }

// TopN 按分数降序取前 n 条。
func TopN(in []Scored, n int) []Scored {
	sort.Slice(in, func(i, j int) bool { return in[i].Score > in[j].Score })
	if n > 0 && n < len(in) {
		return in[:n]
	}
	return in
}

// Stopwords 中文虚词/疑问词。检索可以保留它们（有助召回），
// 但判定"证据是否真的相关"必须剔除，否则"公司""多少"这类高频虚词会造成假相关 → 该拒答时没拒。
var Stopwords = map[string]bool{
	"的": true, "了": true, "是": true, "在": true, "和": true, "有": true,
	"多": true, "少": true, "多少": true, "几": true, "怎么": true, "如何": true,
	"什么": true, "哪": true, "那": true, "这": true, "请": true, "问": true,
	"一下": true, "可以": true, "些": true, "个": true, "为": true, "对": true,
	"公司": true, "我们": true, "吗": true, "呢": true, "吧": true,
	"需要": true, "要求": true, "规定": true, "情况": true,
}

// ContentTerms 过滤虚词后的实词集合，用于相关性判定。
func ContentTerms(text string) map[string]int {
	all := Bigrams(text)
	out := make(map[string]int)
	for t, n := range all {
		if !Stopwords[t] {
			out[t] = n
		}
	}
	return out
}

// Bigrams 中文单字 + 相邻双字组合，英文/数字按连续串。
func Bigrams(text string) map[string]int {
	out := map[string]int{}
	var tokens []string
	var buf []rune
	flush := func() {
		if len(buf) > 0 {
			tokens = append(tokens, string(buf))
			buf = nil
		}
	}
	for _, r := range strings.ToLower(strings.TrimSpace(text)) {
		cjk := r >= '\u4e00' && r <= '\u9fff'
		switch {
		case cjk:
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
		if isSingleCJK(t) && i+1 < len(tokens) && isSingleCJK(tokens[i+1]) {
			out[t+tokens[i+1]]++
		}
	}
	return out
}

func isSingleCJK(s string) bool {
	r := []rune(s)
	return len(r) == 1 && r[0] >= '\u4e00' && r[0] <= '\u9fff'
}
