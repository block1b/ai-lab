// stage4 工具参数的显式校验层，对标 stage2/schema.go 的 Validate 模式。
//
// 为什么要有这一层：jsonschema tag 只负责生成给模型看的 Schema（描述），
// InferTool 也只做 JSON 反序列化层面的类型转换，"required" 之外的值域/业务约束
// 都不会被强制执行。这里是真正跑在工具函数入口的硬校验，返回可反馈给模型的错误。
// 与 stage2 一致：收集全部违规项，一次性返回，方便模型一轮改对。
package tools

import (
	"errors"
	"fmt"
	"math"
	"strings"
)

// validMetrics 指标白名单——与 MetricInput 的 enum tag、工具描述保持一致。
var validMetrics = map[string]bool{
	"revenue": true, "net_profit": true, "gross_margin": true,
	"rd_spend": true, "overseas_ratio": true,
}

// joinErrs 把多个校验错误合成一条（空则返回 nil）。
func joinErrs(errs []string) error {
	if len(errs) == 0 {
		return nil
	}
	return errors.New(strings.Join(errs, "; "))
}

// Validate 校验计算器参数：非空、仅算术字符、括号配对。
// 注意这里做"格式校验"，除数为 0 等运行期错误仍由 evalSimple 抛出。
func (in CalcInput) Validate() error {
	var errs []string
	expr := strings.ReplaceAll(in.Expression, " ", "")
	if expr == "" {
		errs = append(errs, "expression 不能为空")
		return joinErrs(errs) // 空表达式后续字符检查无意义，提前返回
	}
	for _, r := range expr {
		if !((r >= '0' && r <= '9') || strings.ContainsRune("+-*/%().", r)) {
			errs = append(errs, fmt.Sprintf("expression 含非法字符 %q，仅支持数字与 + - * / %% ( ) .", r))
			break
		}
	}
	depth := 0
	for _, r := range expr {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
			if depth < 0 {
				errs = append(errs, "expression 括号不匹配：右括号多于左括号")
				depth = 0
			}
		}
	}
	if depth > 0 {
		errs = append(errs, "expression 括号不匹配：缺少右括号")
	}
	return joinErrs(errs)
}

// Validate 校验增长率参数：数值必须有限（挡 NaN/Inf），上期不能为 0。
func (in GrowthInput) Validate() error {
	var errs []string
	if math.IsNaN(in.Current) || math.IsInf(in.Current, 0) {
		errs = append(errs, "current 必须是有限数值（不能是 NaN 或无穷）")
	}
	if math.IsNaN(in.Previous) || math.IsInf(in.Previous, 0) {
		errs = append(errs, "previous 必须是有限数值（不能是 NaN 或无穷）")
	}
	if in.Previous == 0 {
		errs = append(errs, "previous 不能为 0（除数不能为零）")
	}
	return joinErrs(errs)
}

// Validate 校验指标查询参数：年份在收录范围内、指标名在白名单内。
func (in MetricInput) Validate() error {
	var errs []string
	if in.Year == 0 {
		errs = append(errs, "year 不能为 0（必填）")
	} else if _, ok := financials[in.Year]; !ok {
		errs = append(errs, fmt.Sprintf("year=%d 未收录，可用年份：2023、2024", in.Year))
	}
	if strings.TrimSpace(in.Metric) == "" {
		errs = append(errs, "metric 不能为空（必填）")
	} else if !validMetrics[in.Metric] {
		errs = append(errs, fmt.Sprintf("metric=%q 不在值域，可用：revenue/net_profit/gross_margin/rd_spend/overseas_ratio", in.Metric))
	}
	return joinErrs(errs)
}

// Validate 校验检索参数：关键词非空。
func (in SearchInput) Validate() error {
	if strings.TrimSpace(in.Query) == "" {
		return errors.New("query 不能为空（必填）")
	}
	return nil
}
