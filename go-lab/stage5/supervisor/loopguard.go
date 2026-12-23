// supervisor/loopguard.go — 防失控：循环检测 + 总步数/总 token 上限。
//
// Host 反复派同一专家（路由振荡）是 Supervisor 特有的失控模式：每次派发都
// 重新调用 ReAct，成本翻倍。这里记录每个专家被派次数，超阈值熔断；同时用
// 全局预算步数与 token 上限兜底，任一触顶即停止派发。
package main

import (
	"fmt"
	"sync"
)

type guardVerdict struct {
	Allowed bool
	Reason  string
}

// LoopGuard 同一 run 内的派发计数与预算护栏。
type LoopGuard struct {
	mu            sync.Mutex
	dispatchCount map[string]int
	totalSteps    int
	maxSteps      int
	maxTokens     int
	usage         *usageAccum
	maxPerExpert  int
	blocked       map[string]bool
}

func newLoopGuard(maxSteps, maxTokens, maxPerExpert int, usage *usageAccum) *LoopGuard {
	if maxSteps <= 0 {
		maxSteps = 12
	}
	if maxPerExpert <= 0 {
		maxPerExpert = 2
	}
	return &LoopGuard{
		dispatchCount: make(map[string]int), blocked: make(map[string]bool),
		maxSteps: maxSteps, maxTokens: maxTokens, maxPerExpert: maxPerExpert, usage: usage,
	}
}

// Check 判断本次派发是否允许；不修改计数（由 Commit 在真正派发后调用）。
func (g *LoopGuard) Check(name string) guardVerdict {
	if g == nil {
		return guardVerdict{Allowed: true}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.blocked[name] {
		return guardVerdict{Reason: fmt.Sprintf("专家 %s 已被循环熔断", name)}
	}
	if g.dispatchCount[name] >= g.maxPerExpert {
		return guardVerdict{Reason: fmt.Sprintf("专家 %s 被派 %d 次，超过单专家上限 %d", name, g.dispatchCount[name], g.maxPerExpert)}
	}
	if g.totalSteps >= g.maxSteps {
		return guardVerdict{Reason: fmt.Sprintf("总步数 %d 已达上限 %d", g.totalSteps, g.maxSteps)}
	}
	if g.maxTokens > 0 && g.usage != nil && g.usage.total() >= g.maxTokens {
		return guardVerdict{Reason: fmt.Sprintf("token 用量 %d 已达上限 %d", g.usage.total(), g.maxTokens)}
	}
	return guardVerdict{Allowed: true}
}

// Commit 记录一次真实派发；n 是本次消耗的步数。
func (g *LoopGuard) Commit(name string, n int) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.dispatchCount[name]++
	g.totalSteps += n
}

// Block 显式熔断某专家（连续循环时由编排层调用）。
func (g *LoopGuard) Block(name string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.blocked[name] = true
}

func (g *LoopGuard) DispatchCount(name string) int {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.dispatchCount[name]
}
