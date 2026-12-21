// plan/checkpoint_cas_test.go — 断点乐观锁（CAS）并发写验证。
package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// 两个独立的 sql.DB 指向同一个共享内存库，模拟两个进程抢同一 runID。
func newPairSQLiteCheckpoints(t *testing.T, tag string) (*sqlCheckpoint, *sqlCheckpoint) {
	t.Helper()
	dsn := "file:cas-" + tag + "-" + strconv.FormatInt(time.Now().UnixNano(), 10) +
		"?mode=memory&cache=shared&_pragma=busy_timeout(5000)"
	s1, err := openSQLiteCheckpoint(dsn)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := openSQLiteCheckpoint(dsn)
	if err != nil {
		s1.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { s1.Close(); s2.Close() })
	return s1, s2
}

// 两个执行者读出同一 version，各完成不同步骤后并发 Save：
// 后写者必须重读合并，不能把先写者的 Done 覆盖掉。
func TestSQLCheckpointCASMergeConcurrentSaves(t *testing.T) {
	s1, s2 := newPairSQLiteCheckpoints(t, "merge")
	ctx := context.Background()
	steps := []Step{{ID: "a", Tool: "get_metric"}, {ID: "b", Tool: "get_metric"}}
	if err := s1.Save(ctx, &StepSnapshot{RunID: "r", Question: "q", Steps: steps,
		Done: map[string]*StepResult{}}); err != nil {
		t.Fatal(err)
	}

	base1, err := s1.Load(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	base2, err := s2.Load(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	if base1.Version != 1 || base2.Version != 1 {
		t.Fatalf("两执行者应读到同一 version=1，实际 %d / %d", base1.Version, base2.Version)
	}
	base1.Done["a"] = &StepResult{StepID: "a", Output: "A"}
	base2.Done["b"] = &StepResult{StepID: "b", Output: "B"}

	errs := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); errs[0] = s1.Save(ctx, base1) }()
	go func() { defer wg.Done(); errs[1] = s2.Save(ctx, base2) }()
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("并发 Save 不应报错: %v / %v", errs[0], errs[1])
	}

	final, err := s1.Load(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	if final.Done["a"] == nil || final.Done["b"] == nil {
		t.Fatalf("Done 应合并且不互相覆盖，实际 %+v", final.Done)
	}
	if final.Version != 3 { // 首次 INSERT=1，两次成功 CAS 各 +1
		t.Fatalf("version 应为 3，实际 %d", final.Version)
	}
}

// 确定性触发冲突：两个执行者都基于 version=1，第一个写成功后 version=2，
// 第二个用旧 version 写必然 RowsAffected=0 → 重读合并重试，不能丢结果。
func TestSQLCheckpointCASConflictRetryDeterministic(t *testing.T) {
	s1, s2 := newPairSQLiteCheckpoints(t, "conflict-retry")
	ctx := context.Background()
	steps := []Step{{ID: "a", Tool: "get_metric"}, {ID: "b", Tool: "get_metric"}}
	if err := s1.Save(ctx, &StepSnapshot{RunID: "r", Question: "q", Steps: steps,
		Done: map[string]*StepResult{}}); err != nil {
		t.Fatal(err)
	}
	first, _ := s1.Load(ctx, "r")
	second, _ := s2.Load(ctx, "r") // 同样是 version=1

	first.Done["a"] = &StepResult{StepID: "a", Output: "A"}
	if err := s1.Save(ctx, first); err != nil { // 成功 → version=2
		t.Fatal(err)
	}
	second.Done["b"] = &StepResult{StepID: "b", Output: "B"}
	if err := s2.Save(ctx, second); err != nil { // version=1 冲突 → 重读 version=2 合并 → version=3
		t.Fatal(err)
	}

	final, _ := s1.Load(ctx, "r")
	if final.Done["a"] == nil || final.Done["b"] == nil {
		t.Fatalf("冲突重试后应合并两方 Done，实际 %+v", final.Done)
	}
	if final.Version != 3 {
		t.Fatalf("version 应为 3，实际 %d", final.Version)
	}
}

// 两个执行者同时首次写入（都没有先 Load）：一个 INSERT 成功，
// 另一个走 DO NOTHING → 重读合并，最终两方结果都在。
func TestSQLCheckpointCASConcurrentFirstInsert(t *testing.T) {
	s1, s2 := newPairSQLiteCheckpoints(t, "first-insert")
	ctx := context.Background()
	snap1 := &StepSnapshot{RunID: "r", Question: "q",
		Steps: []Step{{ID: "a", Tool: "get_metric"}},
		Done:  map[string]*StepResult{"a": {StepID: "a", Output: "A"}}}
	snap2 := &StepSnapshot{RunID: "r", Question: "q",
		Steps: []Step{{ID: "b", Tool: "get_metric"}},
		Done:  map[string]*StepResult{"b": {StepID: "b", Output: "B"}}}

	errs := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); errs[0] = s1.Save(ctx, snap1) }()
	go func() { defer wg.Done(); errs[1] = s2.Save(ctx, snap2) }()
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("并发首次 Save 不应报错: %v / %v", errs[0], errs[1])
	}

	final, err := s1.Load(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	if final.Done["a"] == nil || final.Done["b"] == nil {
		t.Fatalf("首次并发写也应合并 Done，实际 %+v", final.Done)
	}
	if final.Version != 2 { // 一次 INSERT + 一次 CAS 更新
		t.Fatalf("version 应为 2，实际 %d", final.Version)
	}
}

// Steps / Question 以首次固化值为准，后写者不能替换 DAG。
func TestSQLCheckpointCASKeepsFirstDAG(t *testing.T) {
	s1, s2 := newPairSQLiteCheckpoints(t, "first-dag")
	ctx := context.Background()
	first := []Step{{ID: "a", Tool: "get_metric"}, {ID: "b", Tool: "get_metric"}}
	if err := s1.Save(ctx, &StepSnapshot{RunID: "r", Question: "原问题", Steps: first,
		Done: map[string]*StepResult{}}); err != nil {
		t.Fatal(err)
	}
	base, _ := s2.Load(ctx, "r")
	base.Steps = []Step{{ID: "zzz", Tool: "rag_search"}} // 模拟第二次规划漂移
	if err := s2.Save(ctx, base); err != nil {
		t.Fatal(err)
	}
	final, _ := s1.Load(ctx, "r")
	if len(final.Steps) != 2 || final.Steps[0].ID != "a" {
		t.Fatalf("Steps 应保持首次固化值，实际 %+v", final.Steps)
	}
	if final.Question != "原问题" {
		t.Fatalf("Question 应保持首次固化值，实际 %q", final.Question)
	}
}

// 同一 runID 换问题必须拒绝，防止两个不同任务共用断点。
func TestSQLCheckpointCASRejectsQuestionMismatch(t *testing.T) {
	s1, s2 := newPairSQLiteCheckpoints(t, "question-mismatch")
	ctx := context.Background()
	if err := s1.Save(ctx, &StepSnapshot{RunID: "r", Question: "问题A",
		Steps: []Step{{ID: "a", Tool: "get_metric"}}, Done: map[string]*StepResult{}}); err != nil {
		t.Fatal(err)
	}
	base, _ := s2.Load(ctx, "r")
	base.Question = "问题B"
	err := s2.Save(ctx, base)
	if err == nil {
		t.Fatal("期望 Question 不一致被拒绝")
	}
	expected := fmt.Sprintf("runID %q 已绑定问题", "r")
	if !strings.Contains(err.Error(), expected) {
		t.Fatalf("错误信息应指出绑定冲突，实际 %v", err)
	}
}
