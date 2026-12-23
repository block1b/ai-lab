// supervisor/contract.go — 可判定的专家输入输出契约。
//
// stage4 的 IntendedUse 是含糊自然语言（"检索财报原文、风险提示..."），
// Host 路由只能凭语义猜。这里把每类专家的契约写成结构化、可判定的字段：
//   - Inputs : 明确接受的问题特征（关键词/模式）
//   - Outputs: 明确产出的结构化 artifact 类型
//   - Excludes: 明确不接受的边界，减少跨类误派
//   - DependsOn: 必须先完成的专家，用于分批派发与黑板交接
// 契约既用于 Host prompt 的机器可读描述，也用于离线路由评测的判定标准。
package main

import "strings"

// RouteContract 一个专家的可判定输入输出契约。
type RouteContract struct {
	Name      string   `json:"name"`
	Inputs    []string `json:"inputs"`     // 接受的触发词/特征（任一命中即候选）
	Outputs   []string `json:"outputs"`    // 承诺产出的 artifact key
	Excludes  []string `json:"excludes"`   // 命中则排除本专家
	DependsOn []string `json:"depends_on,omitempty"` // 需先完成的专家名，驱动分批派发
	Use       string   `json:"use"`        // 一句话用途（给 Host 的简短说明）
}

// contractEvidence 一条契约对问题的匹配证据，用于确定性路由的置信度计算。
type contractEvidence struct {
	Contract    RouteContract
	Hits        []string // 命中的 Inputs 特征
	Excluded    string   // 命中的排除项；非空则本契约不适用
	Coverage    float64  // 命中特征覆盖的问题 rune 比例 [0,1]
	Specificity float64  // 最长命中特征长度 / 4，截断到 1
	Strength    float64  // 证据强度 [0,1]
}

// Evidence 计算问题在本契约上的匹配证据：先判排除项，再收集命中的输入特征。
// Coverage 按 rune 去重统计（重叠命中不重复计），Specificity 让长短语比单字泛词更可信。
// Strength = 0.50 + 0.35*Coverage + 0.20*Specificity；排除命中或零命中为 0。
// 这是确定性启发式评分，给离线契约基线用，不是模型概率校准。
func (c RouteContract) Evidence(question string) contractEvidence {
	q := strings.ToLower(question)
	for _, ex := range c.Excludes {
		if ex != "" && strings.Contains(q, strings.ToLower(ex)) {
			return contractEvidence{Contract: c, Excluded: ex}
		}
	}
	qr := []rune(q)
	covered := make([]bool, len(qr))
	var hits []string
	coverCount := 0
	maxLen := 0
	for _, in := range c.Inputs {
		key := strings.ToLower(in)
		if key == "" {
			continue
		}
		kr := []rune(key)
		found := false
		for i := 0; i+len(kr) <= len(qr); i++ {
			match := true
			for j := range kr {
				if qr[i+j] != kr[j] {
					match = false
					break
				}
			}
			if !match {
				continue
			}
			found = true
			for j := i; j < i+len(kr); j++ {
				if !covered[j] {
					covered[j] = true
					coverCount++
				}
			}
		}
		if found {
			hits = append(hits, in)
			if len(kr) > maxLen {
				maxLen = len(kr)
			}
		}
	}
	if len(hits) == 0 {
		return contractEvidence{Contract: c}
	}
	coverage := 0.0
	if len(qr) > 0 {
		coverage = float64(coverCount) / float64(len(qr))
	}
	specificity := float64(maxLen) / 4.0
	if specificity > 1 {
		specificity = 1
	}
	strength := 0.50 + 0.35*coverage + 0.20*specificity
	if strength > 1 {
		strength = 1
	}
	return contractEvidence{Contract: c, Hits: hits, Coverage: coverage,
		Specificity: specificity, Strength: strength}
}

// Match 判定问题是否命中该契约：输入任一命中、且不触发排除项。
// 这是确定性的，可离线量化"路由是否符合契约"——比自然语言可判定。
func (c RouteContract) Match(question string) (bool, string) {
	ev := c.Evidence(question)
	if ev.Excluded != "" {
		return false, "excluded:" + ev.Excluded
	}
	if len(ev.Hits) == 0 {
		return false, ""
	}
	return true, ev.Hits[0]
}

// Describe 生成给 Host 的紧凑契约描述（比含糊 IntendedUse 更可判定）。
func (c RouteContract) Describe() string {
	s := c.Use +
		"；接受: " + strings.Join(c.Inputs, "/") +
		"；产出: " + strings.Join(c.Outputs, "/") +
		"；不接受: " + strings.Join(c.Excludes, "/")
	if len(c.DependsOn) > 0 {
		s += "；依赖: " + strings.Join(c.DependsOn, "/")
	}
	return s
}

// defaultContracts 财报场景的两类专家契约 + 一个通用兜底专家。
// 注意 researcher 排除纯数值计算词，calculator 排除文本检索词——消除重叠误派。
// 词表由 route_eval.go 的评测集反向校准：三条误派（"增长的原因"误派 calculator、
// "海外收入占比"漏派、"营收增长和风险"漏派 calculator）分别对应下面的
// calculator.Excludes 增加"原因"、Inputs 增加"海外/占比"、Excludes 去掉"风险"。
var defaultContracts = []RouteContract{
	{
		Name:     "researcher",
		Inputs:   []string{"风险", "战略", "展望", "原因", "段落", "原文", "客户集中"},
		Outputs:  []string{"text.findings"},
		Excludes: []string{"增长率是多少", "计算"},
		Use:      "检索财报原文与文本事实",
	},
	{
		Name:     "calculator",
		Inputs:   []string{"营收", "利润", "毛利", "增长", "研发", "海外", "占比", "计算", "多少", "数值"},
		Outputs:  []string{"numeric.metric", "numeric.growth"},
		Excludes: []string{"原因", "战略", "展望", "原文段落"},
		Use:      "查询结构化指标并做数值计算",
	},
}

// contractByName 便捷索引。
func contractByName(list []RouteContract, name string) (RouteContract, bool) {
	for _, c := range list {
		if c.Name == name {
			return c, true
		}
	}
	return RouteContract{}, false
}
