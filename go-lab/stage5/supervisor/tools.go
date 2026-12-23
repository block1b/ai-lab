// supervisor/tools.go — 工具集内联副本 + 动态工具集构造（权限/租户过滤）。
//
// 替换 stage4 supervisor.go 的静态 filterTools：同类工具按请求上下文的
// 租户与权限动态裁剪， Specialist 只拿到自己被授权的子集。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
)

type calcInput struct {
	Expression string `json:"expression" jsonschema:"required" jsonschema_description:"算术表达式，支持 + - * / %"`
}
type growthInput struct {
	Current  float64 `json:"current" jsonschema:"required" jsonschema_description:"本期数值"`
	Previous float64 `json:"previous" jsonschema:"required" jsonschema_description:"上期数值，不能为 0"`
}
type metricInput struct {
	Year   int    `json:"year" jsonschema:"required,enum=2023,enum=2024" jsonschema_description:"年份"`
	Metric string `json:"metric" jsonschema:"required,enum=revenue,enum=net_profit,enum=gross_margin,enum=rd_spend,enum=overseas_ratio" jsonschema_description:"指标名"`
}
type searchInput struct {
	Query string `json:"query" jsonschema:"required" jsonschema_description:"检索关键词"`
}

var financials = map[int]map[string]float64{
	2024: {"revenue": 12.8, "net_profit": 1.9, "gross_margin": 45.2, "rd_spend": 1.54, "overseas_ratio": 32.0},
	2023: {"revenue": 10.0, "net_profit": 1.4, "gross_margin": 42.0, "rd_spend": 1.2, "overseas_ratio": 28.0},
}
var corpus = []string{
	"公司 2024 年营业收入 12.8 亿元，同比增长 28%。净利润 1.9 亿元。",
	"2024 年毛利率为 45.2%，较上年提升 3.2 个百分点。研发投入占营业收入的 12%。",
	"公司面临供应链成本波动风险、海外市场汇率风险以及行业竞争加剧风险。前五大客户收入占比为 45%，客户集中度较高。",
	"海外收入占比为 32%，汇率波动对利润有一定影响。未来目标将海外收入占比提升至 45%。",
}

// toolPermissions 每个工具的授权标签：租户可见 + 所需 scope。
// 生产上这张表来自权限系统；这里内联成可注入数据，便于单测覆盖越权裁剪。
type toolPerm struct {
	Tenants []string // 允许租户，空表示全部
	Scopes  []string // 所需 scope，空表示无要求
}

var defaultToolPerms = map[string]toolPerm{
	"calculate":   {},
	"growth_rate": {},
	"get_metric":  {Scopes: []string{"finance:read"}},
	"rag_search":  {Scopes: []string{"corpus:read"}},
}

func buildTools() (map[string]tool.InvokableTool, error) {
	calcT, err := utils.InferTool("calculate", "安全算术计算器，支持 + - * / %", calc)
	if err != nil {
		return nil, err
	}
	growthT, err := utils.InferTool("growth_rate", "计算增长率百分比", growth)
	if err != nil {
		return nil, err
	}
	metricT, err := utils.InferTool("get_metric", "查询财报结构化指标，输出 JSON", metric)
	if err != nil {
		return nil, err
	}
	searchT, err := utils.InferTool("rag_search", "检索财报文本段落", search)
	if err != nil {
		return nil, err
	}
	return map[string]tool.InvokableTool{
		"calculate": calcT, "growth_rate": growthT,
		"get_metric": metricT, "rag_search": searchT,
	}, nil
}

// requestContext 一次请求的权限上下文：租户身份 + 已授予 scope。
type requestContext struct {
	Tenant string
	Scopes map[string]bool
}

// authorized 判断某工具对当前请求是否可见（租户 + scope 双重过滤）。
func authorized(name string, perm toolPerm, rc requestContext) bool {
	if len(perm.Tenants) > 0 {
		ok := false
		for _, t := range perm.Tenants {
			if t == rc.Tenant {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	for _, s := range perm.Scopes {
		if !rc.Scopes[s] {
			return false
		}
	}
	return true
}

// buildSpecialistTools 按专家白名单 + 请求权限动态构造工具集。
// allowed 是该专家声明的工具白名单（如 calculator 只允许数值工具），
// 返回的工具还必须通过 tenant/scope 过滤——两个条件取交集。
func buildSpecialistTools(all map[string]tool.InvokableTool, perms map[string]toolPerm,
	allowed []string, rc requestContext) (map[string]tool.InvokableTool, []string) {
	want := make(map[string]bool, len(allowed))
	for _, n := range allowed {
		want[n] = true
	}
	out := make(map[string]tool.InvokableTool, len(allowed))
	var denied []string
	for name, t := range all {
		if !want[name] {
			continue
		}
		perm, ok := perms[name]
		if !ok {
			perm = toolPerm{}
		}
		if authorized(name, perm, rc) {
			out[name] = t
		} else {
			denied = append(denied, name)
		}
	}
	return out, denied
}

func calc(_ context.Context, in *calcInput) (string, error) {
	if in == nil || strings.TrimSpace(in.Expression) == "" {
		return "", fmt.Errorf("参数校验失败: expression 为空")
	}
	expr := strings.ReplaceAll(in.Expression, " ", "")
	for _, r := range expr {
		if !((r >= '0' && r <= '9') || r == '.' || strings.ContainsRune("+-*/%()", r)) {
			return "", fmt.Errorf("参数校验失败: 非法字符 %q", r)
		}
	}
	v, err := evalSimple(expr)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s = %g", in.Expression, v), nil
}

func growth(_ context.Context, in *growthInput) (string, error) {
	if in == nil || in.Previous == 0 {
		return "", fmt.Errorf("参数校验失败: previous 不能为 0")
	}
	r := (in.Current - in.Previous) / in.Previous * 100
	return fmt.Sprintf("增长率 = (%g - %g) / %g × 100%% = %.1f%%", in.Current, in.Previous, in.Previous, r), nil
}

func metric(_ context.Context, in *metricInput) (string, error) {
	if in == nil || financials[in.Year] == nil {
		return "", fmt.Errorf("参数校验失败: 年份不支持")
	}
	v, ok := financials[in.Year][in.Metric]
	if !ok {
		return "", fmt.Errorf("参数校验失败: 未知 metric %q", in.Metric)
	}
	b, err := json.Marshal(map[string]any{"year": in.Year, "metric": in.Metric, "value": v})
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func search(_ context.Context, in *searchInput) (string, error) {
	if in == nil || strings.TrimSpace(in.Query) == "" {
		return "", fmt.Errorf("参数校验失败: query 为空")
	}
	q := bigramSet(in.Query)
	type hit struct {
		score int
		text  string
	}
	var hits []hit
	for _, text := range corpus {
		t := bigramSet(text)
		n := 0
		for g := range q {
			if t[g] {
				n++
			}
		}
		if n > 0 {
			hits = append(hits, hit{n, text})
		}
	}
	if len(hits) == 0 {
		return "财报中未检索到相关内容", nil
	}
	for i := 0; i < len(hits); i++ {
		for j := i + 1; j < len(hits); j++ {
			if hits[j].score > hits[i].score {
				hits[i], hits[j] = hits[j], hits[i]
			}
		}
	}
	out := make([]string, 0, 3)
	for i := 0; i < 3 && i < len(hits); i++ {
		out = append(out, fmt.Sprintf("[%d] %s", i+1, hits[i].text))
	}
	return strings.Join(out, "\n\n"), nil
}

func bigramSet(s string) map[string]bool {
	out := map[string]bool{}
	var runes []rune
	for _, r := range strings.ToLower(s) {
		if r >= '\u4e00' && r <= '\u9fff' || r >= '0' && r <= '9' {
			runes = append(runes, r)
		}
	}
	for i := 0; i+1 < len(runes); i++ {
		out[string(runes[i:i+2])] = true
	}
	return out
}

func evalSimple(expr string) (float64, error) {
	p := &exprParser{s: expr}
	v, err := p.expr()
	if err != nil {
		return 0, err
	}
	if p.pos != len(p.s) {
		return 0, fmt.Errorf("表达式解析错误，剩余: %s", p.s[p.pos:])
	}
	return v, nil
}

type exprParser struct {
	s   string
	pos int
}

func (p *exprParser) expr() (float64, error) {
	v, err := p.term()
	if err != nil {
		return 0, err
	}
	for p.pos < len(p.s) && (p.s[p.pos] == '+' || p.s[p.pos] == '-') {
		op := p.s[p.pos]
		p.pos++
		r, err := p.term()
		if err != nil {
			return 0, err
		}
		if op == '+' {
			v += r
		} else {
			v -= r
		}
	}
	return v, nil
}

func (p *exprParser) term() (float64, error) {
	v, err := p.factor()
	if err != nil {
		return 0, err
	}
	for p.pos < len(p.s) && strings.ContainsRune("*/%", rune(p.s[p.pos])) {
		op := p.s[p.pos]
		p.pos++
		r, err := p.factor()
		if err != nil {
			return 0, err
		}
		switch op {
		case '*':
			v *= r
		case '/':
			if r == 0 {
				return 0, fmt.Errorf("除数不能为 0")
			}
			v /= r
		case '%':
			if int(r) == 0 {
				return 0, fmt.Errorf("模数不能为 0")
			}
			v = float64(int(v) % int(r))
		}
	}
	return v, nil
}

func (p *exprParser) factor() (float64, error) {
	if p.pos >= len(p.s) {
		return 0, fmt.Errorf("表达式不完整")
	}
	if p.s[p.pos] == '(' {
		p.pos++
		v, err := p.expr()
		if err != nil {
			return 0, err
		}
		if p.pos >= len(p.s) || p.s[p.pos] != ')' {
			return 0, fmt.Errorf("缺少右括号")
		}
		p.pos++
		return v, nil
	}
	start := p.pos
	for p.pos < len(p.s) && ((p.s[p.pos] >= '0' && p.s[p.pos] <= '9') || p.s[p.pos] == '.') {
		p.pos++
	}
	if start == p.pos {
		return 0, fmt.Errorf("期望数字，实际: %c", p.s[p.pos])
	}
	return strconv.ParseFloat(p.s[start:p.pos], 64)
}
