// supervisor/trace.go — 每次 Run 独立的 span 轨迹，带 parent span 与 specialist 标识。
//
// stage4 的 host 图回调共享闭包状态，并发调用会串；这里 SupTrace 每次 run 新建，
// 经 context 下发。每个 span 带 ParentID（host span 为根）与 Specialist 标识，
// 可定位是哪一环慢或错——对应 README"防失控"清单。
package main

import (
	"context"
	"sync"
	"time"
)

type supTraceCtxKey struct{}

// Span 一次可观测调用。start 是内部计时起点，不序列化。
type Span struct {
	ID         int           `json:"id"`
	ParentID   int           `json:"parent_id"`   // host span 的 ParentID = 0
	Phase      string        `json:"phase"`       // route / specialist / summarize / guard
	Batch      int           `json:"batch,omitempty"` // 派发批次（1-based，单批为 1）
	BackgroundKeys  []string      `json:"background_keys,omitempty"` // 注入 prompt 的背景 artifact key（复用记录）
	BackgroundBytes int           `json:"background_bytes,omitempty"` // 注入背景文本的字节数
	Specialist string        `json:"specialist"`  // 该 span 属于哪个专家（host 为空）
	Name       string        `json:"name"`
	Duration   time.Duration `json:"duration"`
	Error      string        `json:"error,omitempty"`
	Degraded   bool          `json:"degraded,omitempty"`
	Status     string        `json:"status"` // ok / error / degraded / blocked
	start      time.Time
}

// SupTrace 单次运行的轨迹，mu 保护并发 specialist span 与冻结快照的读写。
type SupTrace struct {
	mu      sync.Mutex
	RunID   string
	Started time.Time
	spans   []Span
	nextID  int
	Usage   *usageAccum   // 本次 run 的实时子账本（共享指针，仅 run 内写入）
	usage   usageSnapshot // run 结束时冻结的增量快照
}

func newSupTrace(runID string, usage *usageAccum) *SupTrace {
	return &SupTrace{RunID: runID, Started: time.Now(), Usage: usage}
}

// FreezeUsage 冻结本次 run 的 token 增量快照，之后父账本继续累加也不再影响它。
func (t *SupTrace) FreezeUsage() usageSnapshot {
	if t == nil {
		return usageSnapshot{}
	}
	s := t.Usage.snapshot()
	t.mu.Lock()
	t.usage = s
	t.mu.Unlock()
	return s
}

// UsageSnapshot 返回冻结的本次 run 增量快照。
func (t *SupTrace) UsageSnapshot() usageSnapshot {
	if t == nil {
		return usageSnapshot{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.usage
}

// NewSpan 分配一个 span id，返回该 span 供后续 Finish 写回。
func (t *SupTrace) NewSpan(parent int, phase, specialist, name string) Span {
	if t == nil {
		return Span{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.nextID++
	return Span{ID: t.nextID, ParentID: parent, Phase: phase, Specialist: specialist,
		Name: name, start: time.Now()}
}

// Finish 记录 span 的耗时与结果（值拷贝写回，调用方持有 span 值）。
func (t *SupTrace) Finish(s Span, err error) Span {
	if err != nil {
		s.Error = err.Error()
		s.Status = "error"
	} else if s.Status == "" {
		s.Status = "ok"
	}
	if !s.start.IsZero() {
		s.Duration = time.Since(s.start)
	}
	t.Add(s)
	return s
}

// Add 直接写入一个已构造好的 span（用于并发 specialist 结果）。
func (t *SupTrace) Add(s Span) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.spans = append(t.spans, s)
}

func (t *SupTrace) Snapshot() []Span {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]Span(nil), t.spans...)
}

// SpecialistSpans 只取 specialist span，用于验收"每个 span 带 specialist 标识"。
func (t *SupTrace) SpecialistSpans() []Span {
	var out []Span
	for _, s := range t.Snapshot() {
		if s.Phase == "specialist" && s.Specialist != "" {
			out = append(out, s)
		}
	}
	return out
}

func withSupTrace(ctx context.Context, t *SupTrace) context.Context {
	return context.WithValue(ctx, supTraceCtxKey{}, t)
}

func supTraceFromCtx(ctx context.Context) *SupTrace {
	if t, ok := ctx.Value(supTraceCtxKey{}).(*SupTrace); ok {
		return t
	}
	return nil
}

// hostSpanID 约定根 host span 的 id 恒为 1（NewSpan 第一个分配）。
const hostSpanID = 1
