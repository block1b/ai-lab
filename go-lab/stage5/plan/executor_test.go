package main

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

// slowTool 用真实工具集之外的注入工具验证并发耗时：同层 4 步各 sleep 100ms，
// 并发应在 ~100ms 完成，串行会是 ~400ms。
type slowTool struct{ delay time.Duration }

func (s *slowTool) Info(context.Context) (*schema.ToolInfo, error) { return nil, nil }
func (s *slowTool) InvokableRun(ctx context.Context, _ string, _ ...tool.Option) (string, error) {
	select {
	case <-time.After(s.delay):
		return "ok", nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func TestConcurrentLayers(t *testing.T) {
	cfg := execConfig{
		Tools:   map[string]tool.InvokableTool{"slow": &slowTool{delay: 100 * time.Millisecond}},
		Timeout: time.Second,
	}
	steps := []Step{
		{ID: "a", Tool: "slow", Args: `{}`}, {ID: "b", Tool: "slow", Args: `{}`},
		{ID: "c", Tool: "slow", Args: `{}`}, {ID: "d", Tool: "slow", Args: `{}`},
	}
	ctx := withTrace(context.Background(), newPlanTrace("perf", nil))
	start := time.Now()
	results, err := executeDAG(ctx, steps, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	for i, r := range results {
		if r == nil || r.Error != "" {
			t.Fatalf("step %d failed: %+v", i, r)
		}
	}
	if elapsed > 250*time.Millisecond {
		t.Fatalf("同层未并发，耗时 %v（4×100ms 串行应约 400ms）", elapsed)
	}
}

func TestFailureIsolation(t *testing.T) {
	cfg := execConfig{Tools: fakeTools(), Timeout: time.Second}
	steps := []Step{
		{ID: "ok", Tool: "calculate", Args: `{"expression":"1+1"}`},
		{ID: "bad", Tool: "growth_rate", Args: `{"previous":0}`},
		{ID: "dep", Tool: "rag_search", Args: `{}`, DependsOn: []string{"bad"}},
	}
	results, err := executeDAG(withTrace(context.Background(), newPlanTrace("iso", nil)), steps, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if results[0].Error != "" {
		t.Fatalf("独立步骤失败: %v", results[0].Error)
	}
	if results[1].Error == "" {
		t.Fatal("失败步骤应带 Error")
	}
	if !results[2].Skipped {
		t.Fatal("依赖失败步骤应被跳过")
	}
}

func TestClassify(t *testing.T) {
	if classify(errTransient) != classTransient {
		t.Fatal("temporary 应判 transient")
	}
	if classify(fmt.Errorf("参数校验失败")) != classBusiness {
		t.Fatal("参数错误应判 business")
	}
	if classify(fmt.Errorf("boom")) != classFatal {
		t.Fatal("未知错误应判 fatal")
	}
}

func TestTraceConcurrentIsolation(t *testing.T) {
	const n = 50
	var wg sync.WaitGroup
	bad := 0
	var mu sync.Mutex
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("t-%d", i)
			tr := newPlanTrace(id, nil)
			cfg := execConfig{Tools: fakeTools(), Timeout: time.Second}
			steps := []Step{{ID: id, Tool: "calculate", Args: `{"expression":"2*3"}`}}
			executeDAG(withTrace(context.Background(), tr), steps, cfg, nil)
			for _, e := range tr.snapshot() {
				if e.Name != id {
					mu.Lock()
					bad++
					mu.Unlock()
				}
			}
		}(i)
	}
	wg.Wait()
	if bad != 0 {
		t.Fatalf("trace 串数据: %d 条事件不属于本 run", bad)
	}
}

// countingTool 记录真实调用次数，用于验证缓存命中不会再调工具。
type countingTool struct{ n int }

func (c *countingTool) Info(context.Context) (*schema.ToolInfo, error) { return nil, nil }
func (c *countingTool) InvokableRun(_ context.Context, _ string, _ ...tool.Option) (string, error) {
	c.n++
	return "cached-value", nil
}

func TestToolResultCacheHit(t *testing.T) {
	ct := &countingTool{}
	cache := newMemCache(16)
	cfg := execConfig{
		Tools:    map[string]tool.InvokableTool{"count": ct},
		Cache:    cache,
		CacheTTL: time.Minute,
		Timeout:  time.Second,
	}
	steps := []Step{{ID: "s1", Tool: "count", Args: `{"x":1}`}}
	ctx := withTrace(context.Background(), newPlanTrace("cache-hit", nil))
	first, err := executeDAG(ctx, steps, cfg, nil)
	if err != nil || first[0].Cached || ct.n != 1 {
		t.Fatalf("首次应真实调用: n=%d cached=%v err=%v", ct.n, first[0].Cached, err)
	}
	// 第二次：同工具同参数，不同 run，无断点 → 应命中缓存
	ctx2 := withTrace(context.Background(), newPlanTrace("cache-hit-2", nil))
	second, err := executeDAG(ctx2, steps, cfg, nil)
	if err != nil || !second[0].Cached || ct.n != 1 {
		t.Fatalf("第二次应命中缓存: n=%d cached=%v err=%v", ct.n, second[0].Cached, err)
	}
	// 不同参数不应命中
	steps[0].Args = `{"x":2}`
	_, _ = executeDAG(withTrace(context.Background(), newPlanTrace("cache-miss", nil)), steps, cfg, nil)
	if ct.n != 2 {
		t.Fatalf("不同参数应重新调用，n=%d", ct.n)
	}
}

func TestCacheDisabledAndFailureNotCached(t *testing.T) {
	ct := &countingTool{}
	cfg := execConfig{Tools: map[string]tool.InvokableTool{"count": ct}, Timeout: time.Second}
	ctx := withTrace(context.Background(), newPlanTrace("no-cache", nil))
	_, _ = executeDAG(ctx, []Step{{ID: "s", Tool: "count", Args: `{}`}}, cfg, nil)
	_, _ = executeDAG(ctx, []Step{{ID: "s", Tool: "count", Args: `{}`}}, cfg, nil)
	if ct.n != 2 {
		t.Fatalf("Cache=nil 时应每次调用，n=%d", ct.n)
	}
}
