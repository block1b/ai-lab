package main

import (
	"sync"
	"testing"
)

func TestBackgroundIsolation(t *testing.T) {
	bb := newMemBackground()
	_ = bb.Write("run-1", "k", "v-from-r1", "researcher")
	_ = bb.Write("run-2", "k", "v-from-r2", "calculator")

	a1, ok1 := bb.Read("run-1", "k")
	a2, ok2 := bb.Read("run-2", "k")
	if !ok1 || !ok2 || a1.Value != "v-from-r1" || a2.Value != "v-from-r2" {
		t.Fatalf("runID 隔离失败: %+v / %+v", a1, a2)
	}
	if len(bb.List("run-1")) != 1 || len(bb.List("run-2")) != 1 {
		t.Fatal("List 应按 runID 隔离")
	}
	if a1.Owner != "researcher" {
		t.Error("Owner 未记录")
	}
	// 同 run 同 key 覆盖
	_ = bb.Write("run-1", "k", "v2", "calculator")
	a1, _ = bb.Read("run-1", "k")
	if a1.Value != "v2" || a1.Owner != "calculator" {
		t.Error("同 key 应覆盖")
	}
	bb.Clear("run-1")
	if len(bb.List("run-1")) != 0 || len(bb.List("run-2")) != 1 {
		t.Error("Clear 只清指定 run")
	}
}

func TestBackgroundConcurrent(t *testing.T) {
	bb := newMemBackground()
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_ = bb.Write("r", string(rune('a'+n%26)), "v", "w")
			_, _ = bb.Read("r", "a")
			_ = bb.List("r")
		}(i)
	}
	wg.Wait()
}

func TestBackgroundContext(t *testing.T) {
	text, keys, n := backgroundContext(nil, "r", []string{"findings"})
	if text != "" || len(keys) != 0 || n != 0 {
		t.Error("nil 背景应返回空串")
	}
	bb := newMemBackground()
	text, _, _ = backgroundContext(bb, "empty", []string{"findings"})
	if text != "" {
		t.Error("空 run 应返回空串")
	}
	_ = bb.Write("r", "findings", "风险:汇率波动", "researcher")
	text, keys, n = backgroundContext(bb, "r", nil)
	if text != "" || len(keys) != 0 || n != 0 {
		t.Error("无依赖（allowedKeys 为空）不应注入任何背景内容")
	}
	text, keys, n = backgroundContext(bb, "r", []string{"findings"})
	if !containsSub(text, "[researcher] findings:") || !containsSub(text, "风险:汇率波动") ||
		!sameSet(keys, []string{"findings"}) || n != len(text) {
		t.Errorf("backgroundContext 格式或复用记录错误: text=%q keys=%v bytes=%d", text, keys, n)
	}
}
