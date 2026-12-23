// supervisor/route_eval.go — 路由评测集：量化误派率。
//
// README 任务清单第一项：建路由评测集（每类 30-50 条），量化误派率。
// 这里内联一个最小可运行评测框架 + 样例集；ruleRoute 是确定性的"契约判定路由"，
// 作为离线基线，也用于在真实模型上线前验证路由逻辑/契约边界是否被改坏。
package main

import (
	"fmt"
	"sort"
)

// routeCase 一条带人工标注期望专家的评测样本。
type routeCase struct {
	Question string   `json:"question"`
	Want     []string `json:"want"` // 期望派发的专家集合
}

// routeEvalReport 评测结果：误派率 + 逐条明细。
type routeEvalReport struct {
	Total      int      `json:"total"`
	Correct    int      `json:"correct"`
	Misroute   int      `json:"misroute"`
	Error      int      `json:"error"`
	MisrouteRate float64 `json:"misroute_rate"`
	Details    []routeDetail `json:"details"`
}

type routeDetail struct {
	Question string   `json:"question"`
	Want     []string `json:"want"`
	Got      []string `json:"got"`
	OK       bool     `json:"ok"`
	Reason   string   `json:"reason"`
}

// routeFunc 路由函数签名：可注入真实模型路由或离线规则路由。
type routeFunc func(ctx routeContext, question string) (routeDecision, error)

// routeContext 路由所需的上下文（契约 + 最低置信度）。
type routeContext struct {
	Contracts     []RouteContract
	MinConfidence float64
}

// ruleRoute 的确定性置信度参数（全部作用于 Evidence 算出的证据强度，无固定档位）。
const (
	routeEdgeCoverageFloor = 0.10 // 覆盖率低于此值视为"仅边缘擦词"
	routeEdgeHitPenalty    = 0.20 // 边缘擦词惩罚，足以把置信度压到阈值下
	routeAmbiguityPenalty  = 0.03 // 每多一个竞争专家的歧义惩罚
)

// ruleRoute 确定性契约路由：按证据强度算置信度，再经 decide 应用阈值。
// 命中多个专家取最弱证据（木桶效应）并按竞争数罚分；仅边缘擦词一票降权；
// 无命中返回 0 置信度决策。用于离线评测与契约回归。
func ruleRoute(rc routeContext, question string) (routeDecision, error) {
	var evs []contractEvidence
	for _, c := range rc.Contracts {
		ev := c.Evidence(question)
		if ev.Excluded == "" && len(ev.Hits) > 0 {
			evs = append(evs, ev)
		}
	}
	if len(evs) == 0 {
		return routeDecision{Specialists: []string{}, Reason: "无契约命中", Confidence: 0,
			Fallback: true}, nil
	}
	// 按证据强度降序：decide 低置信度兜底时 Specialists[0] 即最强专家
	sort.Slice(evs, func(i, j int) bool { return evs[i].Strength > evs[j].Strength })
	hits := make([]string, 0, len(evs))
	minStrength := evs[0].Strength
	for _, ev := range evs {
		hits = append(hits, ev.Contract.Name)
		if ev.Strength < minStrength {
			minStrength = ev.Strength
		}
	}
	conf := minStrength - routeAmbiguityPenalty*float64(len(evs)-1)
	if evs[0].Coverage < routeEdgeCoverageFloor {
		conf -= routeEdgeHitPenalty // 长句里只蹭到一个泛词，证据不足以硬派
	}
	if conf < 0 {
		conf = 0
	}
	if conf > 1 {
		conf = 1
	}
	reason := fmt.Sprintf("契约证据命中 coverage=%.2f conf=%.2f", evs[0].Coverage, conf)
	d := decide(routeInput{Specialists: hits, Reason: reason, Confidence: conf}, rc.MinConfidence)
	return withBatches(d, rc.Contracts), nil
}

// sameSet 忽略顺序比较两个专家集合是否相等。
func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	m := make(map[string]int, len(a))
	for _, x := range a {
		m[x]++
	}
	for _, x := range b {
		m[x]--
		if m[x] < 0 {
			return false
		}
	}
	return true
}

// evaluateRouting 跑评测集并返回误派率。routeFn 为 nil 时用 ruleRoute。
func evaluateRouting(cases []routeCase, rc routeContext, fn routeFunc) routeEvalReport {
	if fn == nil {
		fn = ruleRoute
	}
	rep := routeEvalReport{Total: len(cases)}
	for _, c := range cases {
		d, err := fn(rc, c.Question)
		dst := routeDetail{Question: c.Question, Want: c.Want, Got: d.Specialists}
		if err != nil {
			rep.Error++
			dst.Reason = "error:" + err.Error()
			rep.Details = append(rep.Details, dst)
			continue
		}
		if sameSet(d.Specialists, c.Want) {
			rep.Correct++
			dst.OK = true
		} else {
			rep.Misroute++
			dst.Reason = fmt.Sprintf("期望 %v，实际 %v", c.Want, d.Specialists)
		}
		rep.Details = append(rep.Details, dst)
	}
	if rep.Total > 0 {
		rep.MisrouteRate = float64(rep.Misroute) / float64(rep.Total)
	}
	return rep
}

// defaultRouteEvalSet 最小评测集（每类若干条）。生产按 README 扩到每类 30-50 条。
var defaultRouteEvalSet = []routeCase{
	{Question: "公司面临哪些风险？", Want: []string{"researcher"}},
	{Question: "分析一下未来的战略展望", Want: []string{"researcher"}},
	{Question: "原文里关于客户集中度的段落", Want: []string{"researcher"}},
	{Question: "增长的原因是什么", Want: []string{"researcher"}},
	{Question: "2024 年营收是多少", Want: []string{"calculator"}},
	{Question: "计算一下毛利率", Want: []string{"calculator"}},
	{Question: "海外收入占比", Want: []string{"calculator"}},
	{Question: "研发费用数值", Want: []string{"calculator"}},
	{Question: "营收增长和风险分别如何", Want: []string{"researcher", "calculator"}},
}
