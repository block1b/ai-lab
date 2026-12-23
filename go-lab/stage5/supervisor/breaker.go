// supervisor/breaker.go — 单专家熔断 + 失败降级。
//
// 每个 specialist 一个熔断状态机（closed → open → half-open → closed），
// 连续失败到阈值后打开，冷却期内直接短路不再调用，避免拖垮整体。
// 单个专家失败/熔断时返回"部分答案 + 不可用说明"，不中断 Host 汇总。
package main

import (
	"fmt"
	"sync"
	"time"
)

type breakerState int

const (
	breakerClosed breakerState = iota
	breakerOpen
	breakerHalfOpen
)

// Breaker 一个专家的熔断器。线程安全，可被并发请求共享。
type Breaker struct {
	mu          sync.Mutex
	state       breakerState
	failures    int
	successes   int // half-open 下连续成功数
	threshold   int // 连续失败多少次打开
	cooldown      time.Duration
	halfSuccess   int // half-open 下需连续成功多少次才复位
	openedAt      time.Time
	probeInFlight bool // half-open 下是否已有探测在途，限制单探针
	now           func() time.Time // 可注入时钟，便于单测
}

func newBreaker(threshold int, cooldown time.Duration) *Breaker {
	if threshold <= 0 {
		threshold = 3
	}
	if cooldown <= 0 {
		cooldown = 30 * time.Second
	}
	return &Breaker{
		state: breakerClosed, threshold: threshold, cooldown: cooldown,
		halfSuccess: 1, now: time.Now,
	}
}

// Allow 返回本次调用是否被允许；open 状态下冷却到期转为 half-open 并占用唯一探测位。
// half-open 期间只允许一个在途探测，其余并发调用直接拒绝，避免探测流量放大打挂刚恢复的下游。
// 注意：Allow 有状态迁移副作用，不可当作纯查询使用；每次返回 true 都必须配对一次 Record。
func (b *Breaker) Allow() bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case breakerOpen:
		if b.now().Sub(b.openedAt) >= b.cooldown {
			b.state = breakerHalfOpen
			b.successes = 0
			b.probeInFlight = true
			return true
		}
		return false
	case breakerHalfOpen:
		if b.probeInFlight {
			return false
		}
		b.probeInFlight = true
		return true
	default: // closed
		return true
	}
}

// Record 记录一次调用结果，驱动状态机迁移；必须配对 Allow 的每次放行，
// 尤其是 half-open 探测——否则 probeInFlight 不释放会永久拒绝后续探测。
func (b *Breaker) Record(err error) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err == nil {
		if b.state == breakerHalfOpen {
			b.probeInFlight = false
			b.successes++
			if b.successes >= b.halfSuccess {
				b.state = breakerClosed
				b.failures = 0
				b.successes = 0
			}
			return
		}
		b.failures = 0
		return
	}
	if b.state == breakerHalfOpen {
		// half-open 探测失败，立刻回到 open 并重置冷却
		b.state = breakerOpen
		b.openedAt = b.now()
		b.successes = 0
		b.probeInFlight = false
		return
	}
	b.failures++
	if b.failures >= b.threshold {
		b.state = breakerOpen
		b.openedAt = b.now()
		b.probeInFlight = false
	}
}

// State 返回当前状态快照（供 trace/测试读取，不暴露内部计数）。
func (b *Breaker) State() breakerState {
	if b == nil {
		return breakerClosed
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

func (b *Breaker) String() string {
	switch b.State() {
	case breakerOpen:
		return "open"
	case breakerHalfOpen:
		return "half-open"
	default:
		return "closed"
	}
}

// expertResult 一个专家的最终产出（成功 / 降级 / 熔断 / 循环熔断共用）。
type expertResult struct {
	Specialist string `json:"specialist"`
	Answer     string `json:"answer"`
	Evidence   string `json:"evidence"`
	Source     string `json:"source"`
	Confidence float64 `json:"confidence"`
	Status     string `json:"status"` // ok / partial / unavailable / loop-blocked
	Note       string `json:"note,omitempty"`
}

// degradedResult 专家不可用时的降级产物：带明确说明，Host 只基于 evidence 汇总。
func degradedResult(name, reason string) *expertResult {
	return &expertResult{
		Specialist: name,
		Status:     "unavailable",
		Confidence: 0,
		Note:       fmt.Sprintf("专家 %s 不可用：%s。本次答案缺少该部分，请勿据此下结论。", name, reason),
	}
}
