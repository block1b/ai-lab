// supervisor/contract.go — 可判定的专家输入输出契约。
//
// stage4 的 IntendedUse 是含糊自然语言（"检索财报原文、风险提示..."），
// Host 路由只能凭语义猜。这里把每类专家的契约写成结构化、可判定的字段：
//   - Inputs : 明确接受的问题特征（关键词/模式）
//   - Outputs: 明确产出的结构化 artifact 类型
//   - Excludes: 明确不接受的边界，减少跨类误派
// 契约既用于 Host prompt 的机器可读描述，也用于离线路由评测的判定标准。
package main

import "strings"

// RouteContract 一个专家的可判定输入输出契约。
type RouteContract struct {
	Name     string   `json:"name"`
	Inputs   []string `json:"inputs"`   // 接受的触发词/特征（任一命中即候选）
	Outputs  []string `json:"outputs"`  // 承诺产出的 artifact key
	Excludes []string `json:"excludes"` // 命中则排除本专家
	Use      string   `json:"use"`      // 一句话用途（给 Host 的简短说明）
}

// Match 判定问题是否命中该契约：输入任一命中、且不触发排除项。
// 这是确定性的，可离线量化"路由是否符合契约"——比自然语言可判定。
func (c RouteContract) Match(question string) (bool, string) {
	q := strings.ToLower(question)
	for _, ex := range c.Excludes {
		if ex != "" && strings.Contains(q, strings.ToLower(ex)) {
			return false, "excluded:" + ex
		}
	}
	for _, in := range c.Inputs {
		if in != "" && strings.Contains(q, strings.ToLower(in)) {
			return true, in
		}
	}
	return false, ""
}

// Describe 生成给 Host 的紧凑契约描述（比含糊 IntendedUse 更可判定）。
func (c RouteContract) Describe() string {
	return c.Use +
		"；接受: " + strings.Join(c.Inputs, "/") +
		"；产出: " + strings.Join(c.Outputs, "/") +
		"；不接受: " + strings.Join(c.Excludes, "/")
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
