package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRunEndToEnd(t *testing.T) {
	rc := offlineRunConfig(newMemBackground())
	reply, tr, err := run(context.Background(), rc, "e2e-1", "营收增长和风险分别如何")
	if err != nil {
		t.Fatalf("run 失败: %v", err)
	}
	// 两个专家都被派（复合问题），一个降级
	if len(reply.Specialist) != 2 {
		t.Errorf("应派两个专家: %v", reply.Specialist)
	}
	if reply.Status != "partial" || len(reply.Degraded) != 1 {
		t.Errorf("应 partial 且含降级说明: %+v", reply)
	}
	// trace: 1 route + 2 specialist + 1 summarize = 4 span
	if len(tr.Snapshot()) != 4 {
		t.Errorf("span 数应为 4: %d", len(tr.Snapshot()))
	}
	if len(tr.SpecialistSpans()) != 2 {
		t.Errorf("应有 2 个 specialist span: %d", len(tr.SpecialistSpans()))
	}
	if tr.RunID != "e2e-1" {
		t.Errorf("RunID 错误: %s", tr.RunID)
	}
}

func TestRunSingleIntent(t *testing.T) {
	rc := offlineRunConfig(newMemBackground())
	// researcher 成功、calculator 失败；单意图风险问题只派 researcher → 全成功
	reply, _, err := run(context.Background(), rc, "e2e-2", "公司有哪些风险")
	if err != nil {
		t.Fatalf("run 失败: %v", err)
	}
	if len(reply.Specialist) != 1 || reply.Specialist[0] != "researcher" {
		t.Errorf("单意图应只派 researcher: %v", reply.Specialist)
	}
	if reply.Refused || reply.Status == "insufficient_evidence" {
		t.Errorf("有 evidence 不应拒答: %+v", reply)
	}
	if !strings.Contains(reply.Answer, "供应链") {
		t.Errorf("答案应基于 evidence: %s", reply.Answer)
	}
}

func TestRunConcurrentTraceIsolation(t *testing.T) {
	var wg sync.WaitGroup
	errs := make([]error, 30)
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			rc := offlineRunConfig(newMemBackground())
			id := "cc-" + string(rune('a'+n))
			_, tr, err := run(context.Background(), rc, id, "营收多少")
			if err != nil {
				errs[n] = err
				return
			}
			if tr.RunID != id || len(tr.Snapshot()) != 3 {
				errs[n] = &traceMismatch{id, tr.RunID, len(tr.Snapshot())}
			}
		}(i)
	}
	wg.Wait()
	for _, e := range errs {
		if e != nil {
			t.Errorf("并发 trace 串数据: %v", e)
		}
	}
}

type traceMismatch struct {
	want, got string
	n         int
}

func (e *traceMismatch) Error() string {
	return fmt.Sprintf("want runID=%s got=%s spans=%d", e.want, e.got, e.n)
}

func TestSpecialistTimeoutDegrades(t *testing.T) {
	rc := offlineRunConfig(newMemBackground())
	rc.SpecialistTimeout = 10 * time.Millisecond
	rc.Specialist = func(ctx context.Context, s *specialist, q, background string) (*expertResult, error) {
		<-ctx.Done() // 等到超时
		return nil, ctx.Err()
	}
	_, tr, err := run(context.Background(), rc, "timeout-1", "营收多少")
	if err != nil {
		t.Fatalf("单专家超时不应让 run 失败: %v", err)
	}
	spans := tr.SpecialistSpans()
	if len(spans) != 1 || spans[0].Status != "error" {
		t.Errorf("超时专家 span 应标 error: %+v", spans)
	}
}
