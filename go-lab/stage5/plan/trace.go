// plan/trace.go — 可观测：每次 Run 独立 trace 实例，通过返回值/context 传递。
//
// stage4 planning.go 的 trace 是 BuildPlanGraph 闭包里的单例 PlanResult，
// 并发 run 会互相覆盖。这里改成每次 NewPlanTrace 一个实例，由 run 持有并返回，
// 节点通过 ctx 取（WithTrace/TraceFromCtx），彻底消除共享可变状态。
package main

import (
	"context"
	"sync"
	"time"
)

type traceCtxKey struct{}

// PlanTrace 单次运行的轨迹，mu 保护并发写入（同层步骤并发 add）。
type PlanTrace struct {
	mu      sync.Mutex
	RunID   string
	Events  []PlanEvent
	Started time.Time
	Usage   *usageAccum
}

// PlanEvent 一个可观测事件：plan 节点的尝试、step 执行、summarize、verify 都记这里。
type PlanEvent struct {
	Phase    string        // plan / step / summarize / verify / checkpoint
	Name     string        // 步骤 ID 或节点名
	Tool     string
	Args     string
	Duration time.Duration
	Error    string
	Cached   bool // 命中 checkpoint 跳过执行
}

func newPlanTrace(runID string, usage *usageAccum) *PlanTrace {
	return &PlanTrace{RunID: runID, Started: time.Now(), Usage: usage}
}

func (t *PlanTrace) add(e PlanEvent) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.Events = append(t.Events, e)
}

func (t *PlanTrace) snapshot() []PlanEvent {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]PlanEvent(nil), t.Events...)
}

// withTrace / traceFromCtx 让图节点从 context 拿到本次 run 的 trace，
// 而不是闭包共享——这是"trace 每次运行独立实例"的落地方式。
func withTrace(ctx context.Context, t *PlanTrace) context.Context {
	return context.WithValue(ctx, traceCtxKey{}, t)
}

func traceFromCtx(ctx context.Context) *PlanTrace {
	if t, ok := ctx.Value(traceCtxKey{}).(*PlanTrace); ok {
		return t
	}
	return nil
}

// parseFailures 统计规划阶段解析/校验失败次数（纳入监控的口径）。
func (t *PlanTrace) parseFailures() int {
	n := 0
	for _, e := range t.snapshot() {
		if e.Phase == "plan" && e.Error != "" {
			n++
		}
	}
	return n
}
