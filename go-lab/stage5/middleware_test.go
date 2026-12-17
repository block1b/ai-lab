package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/compose"
)

// 业务错误转成字符串结果回填，不返回 error 触发 CompositeInterrupt 中断 ReAct。
func TestGovMiddlewareBusinessErrorBackfill(t *testing.T) {
	trace := newRunTrace("test", &usageAccum{})
	cache := newCallCache()
	mw := govMiddleware(govConfig{
		ToolTimeout: time.Second, MaxRetry: 1, Backoff: 0, Trace: trace, Cache: cache,
	})
	called := 0
	next := func(_ context.Context, _ *compose.ToolInput) (*compose.ToolOutput, error) {
		called++
		return nil, errors.New("参数校验失败: year 越界")
	}
	out, err := mw.Invokable(next)(context.Background(), &compose.ToolInput{
		Name: "get_metric", Arguments: `{"year":1900}`, CallID: "c1",
	})
	if err != nil {
		t.Fatalf("业务错误不应返回 error（会中断 agent），得到: %v", err)
	}
	if out == nil || !strings.Contains(out.Result, "参数校验失败") {
		t.Fatalf("错误说明未回填给模型: %+v", out)
	}
	if called != 1 {
		t.Fatalf("业务错误不应重试，实际调用 %d 次", called)
	}
	steps := trace.snapshot()
	if len(steps) != 1 || !strings.Contains(steps[0].Error, "参数校验失败") {
		t.Fatalf("trace 未记录错误: %+v", steps)
	}
}

// 瞬时错误重试；成功后缓存命中不再执行真实工具。
func TestGovMiddlewareTransientRetryAndCallCache(t *testing.T) {
	trace := newRunTrace("test", &usageAccum{})
	cache := newCallCache()
	mw := govMiddleware(govConfig{
		ToolTimeout: time.Second, MaxRetry: 1, Backoff: 0, Trace: trace, Cache: cache,
	})
	called := 0
	next := func(_ context.Context, _ *compose.ToolInput) (*compose.ToolOutput, error) {
		called++
		if called == 1 {
			return nil, errors.New("HTTP 429 rate limit")
		}
		return &compose.ToolOutput{Result: "12.8"}, nil
	}
	endpoint := mw.Invokable(next)
	in := &compose.ToolInput{Name: "get_metric", Arguments: `{"year":2024,"metric":"revenue"}`, CallID: "c2"}

	out1, err1 := endpoint(context.Background(), in)
	if err1 != nil || out1.Result != "12.8" || called != 2 {
		t.Fatalf("瞬时错误应重试一次后成功: out=%+v err=%v called=%d", out1, err1, called)
	}
	out2, err2 := endpoint(context.Background(), in)
	if err2 != nil || out2.Result != "12.8" || called != 2 {
		t.Fatalf("相同参数应命中去重缓存，不再执行工具: called=%d", called)
	}
	steps := trace.snapshot()
	if len(steps) != 2 || !steps[1].Cached {
		t.Fatalf("第二次调用应标记 cached: %+v", steps)
	}
	if steps[0].Args == "" {
		t.Fatal("trace 未记录工具参数")
	}
}

func TestCallCacheKeyCanonicalOrder(t *testing.T) {
	a := callCacheKey("get_metric", `{"year":2024,"metric":"revenue"}`)
	b := callCacheKey("get_metric", `{"metric":"revenue","year":2024}`)
	if a != b {
		t.Fatal("JSON 键顺序不同应归为同一去重键")
	}
}
