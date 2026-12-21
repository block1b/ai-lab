// plan/checkpoint.go — 断点续跑：按 runID 保存每步结果，失败从断点继续。
//
// 方案二要求"节点间加 checkpoint（Redis / DB，key 用 runID），kill 进程后能续跑"。
// 这里用接口 + 文件实现（离线可验证、自包含）：真正上线把 FileCheckpoint
// 换成 RedisCheckpoint 即可，不改执行器。key 就是 runID。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// StepResult 一步的执行结果，序列化进 checkpoint。
type StepResult struct {
	StepID   string `json:"step_id"`
	Tool     string `json:"tool"`
	Output   string `json:"output"`
	Error    string `json:"error,omitempty"`
	Skipped  bool   `json:"skipped,omitempty"` // 依赖失败被跳过
	Cached   bool   `json:"cached,omitempty"`  // 命中工具结果缓存（跨 run）
	Duration int64  `json:"duration_ns"`
}

// StepSnapshot 一个 run 的断点：规划出的 DAG + 已完成步骤结果。
// Version 是乐观锁版本号：Load 时读出，SQL Save 用它做 CAS（WHERE version = ?），
// 防止两个进程用同一 runID 时后写者整体覆盖先写者的结果。
type StepSnapshot struct {
	RunID    string                 `json:"run_id"`
	Question string                 `json:"question"`
	Steps    []Step                 `json:"steps"`
	Done     map[string]*StepResult `json:"done"`
	Version  int64                  `json:"version"`
}

// CheckpointStore 断点存储接口。内存版用于单测并发隔离，文件版用于进程重启续跑。
type CheckpointStore interface {
	Load(ctx context.Context, runID string) (*StepSnapshot, error)
	Save(ctx context.Context, snap *StepSnapshot) error
}

// memCheckpoint 进程内实现，按 runID 隔离，带锁支持并发。
type memCheckpoint struct {
	mu   sync.Mutex
	data map[string]*StepSnapshot
}

func newMemCheckpoint() *memCheckpoint { return &memCheckpoint{data: make(map[string]*StepSnapshot)} }

func (m *memCheckpoint) Load(_ context.Context, runID string) (*StepSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.data[runID]
	if !ok {
		return nil, nil
	}
	return cloneSnapshot(s), nil
}

func (m *memCheckpoint) Save(_ context.Context, s *StepSnapshot) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := cloneSnapshot(s)
	if old := m.data[s.RunID]; old != nil {
		c.Version = old.Version + 1 // 与 SQL 版一致：每次 Save 版本自增
	} else {
		c.Version = 1
	}
	m.data[s.RunID] = c
	return nil
}

func cloneSnapshot(s *StepSnapshot) *StepSnapshot {
	c := &StepSnapshot{
		RunID: s.RunID, Question: s.Question, Version: s.Version,
		Steps: append([]Step(nil), s.Steps...),
		Done:  make(map[string]*StepResult, len(s.Done)),
	}
	for k, v := range s.Done {
		cp := *v
		c.Done[k] = &cp
	}
	return c
}

// fileCheckpoint 落盘实现：每个 runID 一个 JSON 文件。
// key 规则：{dir}/{runID}.json —— 等价于 Redis 的 agent:plan:{runID}。
type fileCheckpoint struct {
	dir string
}

func newFileCheckpoint(dir string) (*fileCheckpoint, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &fileCheckpoint{dir: dir}, nil
}

func (f *fileCheckpoint) path(runID string) string {
	// runID 由调用方生成（时间戳+uuid），这里仍做一次清洗避免路径穿越。
	safe := ""
	for _, r := range runID {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			safe += string(r)
		}
	}
	return filepath.Join(f.dir, safe+".json")
}

func (f *fileCheckpoint) Load(_ context.Context, runID string) (*StepSnapshot, error) {
	b, err := os.ReadFile(f.path(runID))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var s StepSnapshot
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("checkpoint 损坏(%s): %w", runID, err)
	}
	return &s, nil
}

func (f *fileCheckpoint) Save(ctx context.Context, s *StepSnapshot) error {
	c := cloneSnapshot(s)
	if old, err := f.Load(ctx, s.RunID); err != nil {
		return err
	} else if old != nil {
		c.Version = old.Version + 1 // 与 SQL 版一致
	} else {
		c.Version = 1
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := f.path(s.RunID) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, f.path(s.RunID)) // 原子替换，kill 进程不会留下半截文件
}
