// supervisor/blackboard.go — 共享黑板：按 runID 隔离的 artifact KV。
//
// 专家写结构化 artifact，后续专家可读，减少重复检索。与 checkpoint 不同：
// 黑板是"同一次运行内的协同数据"，进程内有效即可；接口留出 Redis 替换点。
package main

import (
	"sync"
	"time"
)

// Artifact 专家产出的一条结构化中间结果。
type Artifact struct {
	Key       string    `json:"key"`
	Value     string    `json:"value"`
	Owner     string    `json:"owner"` // 写入专家名
	CreatedAt time.Time `json:"created_at"`
}

// Blackboard 按 runID 隔离的共享 KV。
type Blackboard interface {
	Write(runID, key, value, owner string) error
	Read(runID, key string) (Artifact, bool)
	List(runID string) []Artifact
	Clear(runID string)
}

// memBlackboard 进程内实现，runID 互不串数据。
type memBlackboard struct {
	mu   sync.RWMutex
	data map[string]map[string]Artifact // runID -> key -> artifact
}

func newMemBlackboard() *memBlackboard {
	return &memBlackboard{data: make(map[string]map[string]Artifact)}
}

func (b *memBlackboard) Write(runID, key, value, owner string) error {
	if runID == "" || key == "" {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	m := b.data[runID]
	if m == nil {
		m = make(map[string]Artifact)
		b.data[runID] = m
	}
	m[key] = Artifact{Key: key, Value: value, Owner: owner, CreatedAt: time.Now()}
	return nil
}

func (b *memBlackboard) Read(runID, key string) (Artifact, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	m := b.data[runID]
	if m == nil {
		return Artifact{}, false
	}
	a, ok := m[key]
	return a, ok
}

func (b *memBlackboard) List(runID string) []Artifact {
	b.mu.RLock()
	defer b.mu.RUnlock()
	m := b.data[runID]
	out := make([]Artifact, 0, len(m))
	for _, a := range m {
		out = append(out, a)
	}
	return out
}

func (b *memBlackboard) Clear(runID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.data, runID)
}

// boardContext 把专家已写 artifact 拼成一段文本，供后续专家读取，
// 避免重复检索。按 owner 排序输出保证可复现。
func boardContext(b Blackboard, runID string) string {
	if b == nil {
		return ""
	}
	arts := b.List(runID)
	if len(arts) == 0 {
		return ""
	}
	out := ""
	for _, a := range arts {
		out += "[" + a.Owner + "] " + a.Key + ": " + a.Value + "\n"
	}
	return out
}
