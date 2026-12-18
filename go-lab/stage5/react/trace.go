// stage5/trace.go — 可观测：每次 Run 独立 trace，天然并发隔离。
package main

import (
	"sync"
	"time"
)

type RunTrace struct {
	mu      sync.Mutex
	RunID   string
	Steps   []Step
	Usage   *usageAccum
	Started time.Time
}

type Step struct {
	Name     string
	Args     string
	Duration time.Duration
	Error    string
	Cached   bool
}

func newRunTrace(runID string, usage *usageAccum) *RunTrace {
	return &RunTrace{RunID: runID, Usage: usage, Started: time.Now()}
}

func (t *RunTrace) add(s Step) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.Steps = append(t.Steps, s)
}

func (t *RunTrace) snapshot() []Step {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]Step(nil), t.Steps...)
}
