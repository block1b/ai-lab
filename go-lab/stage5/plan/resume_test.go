// plan/resume_test.go — 方案 A（断点固定 DAG）的边界单测。
package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/tool"
)

// 同一 runID 换问题必须报错，防止调用方复用 key 导致新旧 DAG 混用。
func TestResumeRejectsQuestionMismatch(t *testing.T) {
	cp := newMemCheckpoint()
	ctx := context.Background()
	steps := []Step{{ID: "s1", Tool: "get_metric", Args: `{"year":2024,"metric":"revenue"}`}}
	if err := cp.Save(ctx, &StepSnapshot{RunID: "r1", Question: "问题A", Steps: steps,
		Done: map[string]*StepResult{}}); err != nil {
		t.Fatal(err)
	}

	planCalls := 0
	rc := runConfig{
		Tools: map[string]tool.InvokableTool{}, CP: cp, Usage: &usageAccum{}, Timeout: time.Second,
		planFn: func(context.Context, string) ([]Step, error) { planCalls++; return steps, nil },
		sumFn:  func(context.Context, string, []*StepResult) (string, error) { return "ok", nil },
	}
	_, _, err := run(ctx, rc, "r1", "问题B")
	if err == nil || !strings.Contains(err.Error(), "换一个 runID") {
		t.Fatalf("期望 runID 复用冲突报错，得到 %v", err)
	}
	if planCalls != 0 {
		t.Fatalf("冲突时不应调用 planFn，实际 %d 次", planCalls)
	}
}

// 复用快照的 plan 事件带 Cached 而非 Error，不能被 parseFailures 误统计。
func TestResumeReuseNotCountedAsParseFailure(t *testing.T) {
	cp := newMemCheckpoint()
	ctx := context.Background()
	steps := []Step{{ID: "s1", Tool: "get_metric", Args: `{"year":2024,"metric":"revenue"}`}}
	if err := cp.Save(ctx, &StepSnapshot{RunID: "r2", Question: "q", Steps: steps,
		Done: map[string]*StepResult{
			"s1": {StepID: "s1", Tool: "get_metric", Output: `{"value":12.8}`},
		}}); err != nil {
		t.Fatal(err)
	}

	rc := runConfig{
		Tools: fakeTools(), CP: cp, Usage: &usageAccum{}, Timeout: time.Second,
		planFn: func(context.Context, string) ([]Step, error) {
			t.Fatal("命中快照时不应调用 planFn")
			return nil, nil
		},
		sumFn: func(context.Context, string, []*StepResult) (string, error) { return "12.8", nil },
	}
	reply, tr, err := run(ctx, rc, "r2", "q")
	if err != nil || reply.Refused {
		t.Fatalf("续跑应成功: err=%v refused=%v", err, reply.Refused)
	}
	if n := tr.parseFailures(); n != 0 {
		t.Fatalf("复用事件不应计入解析失败，实际 %d", n)
	}
}
