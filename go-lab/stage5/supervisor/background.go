// supervisor/background.go — 运行背景：按 runID 隔离的 artifact KV。
//
// 有依赖关系的上游专家把产出写入背景，下一层专家将其作为 SystemMessage 读取，
// 减少重复检索。与 checkpoint 不同：背景是"同一次运行内的协同数据"，
// 进程内有效即可；接口留出 Redis 替换点。
package main

import (
	"fmt"
	"sort"
	"strings"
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

// Background 按 runID 隔离的上游产出背景 KV，供下层专家注入 SystemMessage。
type Background interface {
	Write(runID, key, value, owner string) error
	Read(runID, key string) (Artifact, bool)
	List(runID string) []Artifact
	Clear(runID string)
}

// memBackground 进程内实现，runID 互不串数据。
type memBackground struct {
	mu   sync.RWMutex
	data map[string]map[string]Artifact // runID -> key -> artifact
}

func newMemBackground() *memBackground {
	return &memBackground{data: make(map[string]map[string]Artifact)}
}

func (b *memBackground) Write(runID, key, value, owner string) error {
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

func (b *memBackground) Read(runID, key string) (Artifact, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	m := b.data[runID]
	if m == nil {
		return Artifact{}, false
	}
	a, ok := m[key]
	return a, ok
}

func (b *memBackground) List(runID string) []Artifact {
	b.mu.RLock()
	defer b.mu.RUnlock()
	m := b.data[runID]
	out := make([]Artifact, 0, len(m))
	for _, a := range m {
		out = append(out, a)
	}
	return out
}

func (b *memBackground) Clear(runID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.data, runID)
}

// artifactKeysForContract 返回专家承诺产出的 artifact key；未声明时退回生产者名 key。
func artifactKeysForContract(c RouteContract, specialistName string) []string {
	var keys []string
	for _, k := range c.Outputs {
		if k != "" {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		keys = append(keys, specialistName+".finding")
	}
	return keys
}

// upstreamArtifactKeys 计算当前专家允许读取的上游 artifact key（只看直接 DependsOn）。
// 无依赖返回 nil，表示不注入任何背景内容，避免全量广播带来的 token 浪费与跨依赖污染。
func upstreamArtifactKeys(sp *specialist, specialists []*specialist, contracts []RouteContract) []string {
	if sp == nil {
		return nil
	}
	c := sp.Contract
	if c.Name == "" {
		if cc, ok := contractByName(contracts, sp.Name); ok {
			c = cc
		}
	}
	if len(c.DependsOn) == 0 {
		return nil
	}
	var keys []string
	for _, dep := range c.DependsOn {
		dc, ok := contractByName(contracts, dep)
		if !ok {
			for _, s := range specialists {
				if s != nil && s.Name == dep {
					dc, ok = s.Contract, true
					break
				}
			}
		}
		if ok && len(dc.Outputs) > 0 {
			keys = append(keys, dc.Outputs...)
		} else {
			keys = append(keys, dep+".finding") // 与 artifactKeysForContract 的兜底一致
		}
	}
	return keys
}

// writeSpecialistArtifacts 按契约 Outputs 写入 evidence；缺 Outputs 用 sp.Name+".finding"。
func writeSpecialistArtifacts(b Background, runID string, sp *specialist, evidence string) {
	if b == nil || sp == nil || evidence == "" {
		return
	}
	for _, k := range artifactKeysForContract(sp.Contract, sp.Name) {
		_ = b.Write(runID, k, evidence, sp.Name)
	}
}

// backgroundContext 按 allowedKeys 过滤并排序 artifact，返回拼接文本、命中 key 与字节数。
// allowedKeys 为空表示当前专家无上游依赖，不注入背景；同 owner+value 多 key 仅渲染一行，
// 但 keys 仍保留全部命中项供 span 记录复用。
func backgroundContext(b Background, runID string, allowedKeys []string) (string, []string, int) {
	if b == nil || len(allowedKeys) == 0 {
		return "", nil, 0
	}
	allow := make(map[string]bool, len(allowedKeys))
	for _, k := range allowedKeys {
		if k != "" {
			allow[k] = true
		}
	}
	if len(allow) == 0 {
		return "", nil, 0
	}
	arts := b.List(runID)
	sort.Slice(arts, func(i, j int) bool {
		if arts[i].Key != arts[j].Key {
			return arts[i].Key < arts[j].Key
		}
		return arts[i].Owner < arts[j].Owner
	})
	var out strings.Builder
	var keys []string
	seen := make(map[string]bool)
	for _, a := range arts {
		if !allow[a.Key] {
			continue
		}
		keys = append(keys, a.Key)
		sig := a.Owner + "\x00" + a.Value
		if seen[sig] {
			continue
		}
		seen[sig] = true
		fmt.Fprintf(&out, "[%s] %s: %s\n", a.Owner, a.Key, a.Value)
	}
	text := out.String()
	return text, keys, len(text)
}
