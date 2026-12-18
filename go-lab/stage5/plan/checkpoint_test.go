package main

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestMemCheckpointIsolation(t *testing.T) {
	cp := newMemCheckpoint()
	ctx := context.Background()
	_ = cp.Save(ctx, &StepSnapshot{RunID: "r1", Done: map[string]*StepResult{
		"s": {StepID: "s", Output: "v1"},
	}})
	_ = cp.Save(ctx, &StepSnapshot{RunID: "r2", Done: map[string]*StepResult{
		"s": {StepID: "s", Output: "v2"},
	}})
	a, _ := cp.Load(ctx, "r1")
	b, _ := cp.Load(ctx, "r2")
	if a.Done["s"].Output != "v1" || b.Done["s"].Output != "v2" {
		t.Fatal("runID 隔离失败")
	}
	// 修改返回值不应污染存储（深拷贝）
	a.Done["s"].Output = "tampered"
	a2, _ := cp.Load(ctx, "r1")
	if a2.Done["s"].Output != "v1" {
		t.Fatal("Load 未返回副本，存在共享可变状态")
	}
}

func TestMemCheckpointConcurrent(t *testing.T) {
	cp := newMemCheckpoint()
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := string(rune('a' + i%26))
			_ = cp.Save(context.Background(), &StepSnapshot{RunID: id, Done: map[string]*StepResult{
				"s": {StepID: "s", Output: "x"},
			}})
			_, _ = cp.Load(context.Background(), id)
		}(i)
	}
	wg.Wait()
}

func TestFileCheckpointResume(t *testing.T) {
	dir := filepath.Join(os.TempDir(), "plan-cp-test")
	_ = os.RemoveAll(dir)
	defer os.RemoveAll(dir)
	cp, err := newFileCheckpoint(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if s, _ := cp.Load(ctx, "missing"); s != nil {
		t.Fatal("不存在的 runID 应返回 nil")
	}
	snap := &StepSnapshot{RunID: "abc-123", Question: "q", Steps: []Step{{ID: "s1"}},
		Done: map[string]*StepResult{"s1": {StepID: "s1", Output: "done"}}}
	if err := cp.Save(ctx, snap); err != nil {
		t.Fatal(err)
	}
	got, err := cp.Load(ctx, "abc-123")
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Done["s1"].Output != "done" || got.Question != "q" {
		t.Fatalf("断点读取不符: %+v", got)
	}
	// 原子替换：再次写同名不产生 tmp 残留
	if err := cp.Save(ctx, snap); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "abc-123.json.tmp")); !os.IsNotExist(err) {
		t.Fatal("tmp 文件未清理")
	}
}
