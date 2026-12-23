package main

import (
	"context"
	"strings"
	"sync"
	"testing"
)

// spyBackground 记录写入 key 与清理次数，验证契约 key 与 run 生命周期。
type spyBackground struct {
	inner  *memBackground
	mu     sync.Mutex
	writes []string
	clears int
}

func newSpyBackground() *spyBackground { return &spyBackground{inner: newMemBackground()} }

func (s *spyBackground) Write(runID, key, value, owner string) error {
	s.mu.Lock()
	s.writes = append(s.writes, runID+"/"+key)
	s.mu.Unlock()
	return s.inner.Write(runID, key, value, owner)
}

func (s *spyBackground) Read(runID, key string) (Artifact, bool) {
	return s.inner.Read(runID, key)
}

func (s *spyBackground) List(runID string) []Artifact { return s.inner.List(runID) }

func (s *spyBackground) Clear(runID string) {
	s.mu.Lock()
	s.clears++
	s.mu.Unlock()
	s.inner.Clear(runID)
}

func TestArtifactKeysFollowOutputsAndDependencyScoped(t *testing.T) {
	rc, _ := batchRunConfig()
	spy := newSpyBackground()
	rc.Background = spy

	var calcBackground string
	rc.Specialist = func(_ context.Context, s *specialist, _, background string) (*expertResult, error) {
		if s.Name == "researcher" {
			return &expertResult{Specialist: s.Name, Answer: "12.8",
				Evidence: "2024 年营收 12.8 亿元", Status: "ok"}, nil
		}
		calcBackground = background
		a, ok := spy.Read("contract-1", "text.findings")
		if !ok || a.Owner != "researcher" {
			t.Errorf("应按契约 Outputs 写入 text.findings: %+v ok=%v", a, ok)
		}
		if _, legacy := spy.Read("contract-1", "researcher.finding"); legacy {
			t.Error("声明 Outputs 时不应写生产者名兜底 key")
		}
		return &expertResult{Specialist: s.Name, Answer: "8%",
			Evidence: "12.8 亿元，同比增长 8%", Status: "ok"}, nil
	}

	_, tr, err := run(context.Background(), rc, "contract-1", "分析营收增长和风险")
	if err != nil {
		t.Fatalf("run 失败: %v", err)
	}
	wantWrites := []string{
		"contract-1/text.findings",
		"contract-1/numeric.metric",
	}
	spy.mu.Lock()
	gotWrites := append([]string(nil), spy.writes...)
	clears := spy.clears
	spy.mu.Unlock()
	if !sameSet(gotWrites, wantWrites) {
		t.Fatalf("写入 key 应遵循契约 Outputs: got=%v want=%v", gotWrites, wantWrites)
	}
	if clears != 1 || len(spy.List("contract-1")) != 0 {
		t.Errorf("run 结束应清理背景: clears=%d remain=%d", clears, len(spy.List("contract-1")))
	}
	if !strings.Contains(calcBackground, "[researcher] text.findings: 2024 年营收 12.8 亿元") {
		t.Errorf("下游应按依赖裁剪后读到上游 artifact: %q", calcBackground)
	}
	if strings.Contains(calcBackground, "researcher.finding") {
		t.Errorf("不应出现旧生产者名 key: %q", calcBackground)
	}

	spans := tr.SpecialistSpans()
	if len(spans) != 2 {
		t.Fatalf("应有 2 个 specialist span: %+v", spans)
	}
	if spans[0].BackgroundBytes != 0 || len(spans[0].BackgroundKeys) != 0 {
		t.Errorf("无依赖的首批专家不应读取背景: %+v", spans[0])
	}
	if !sameSet(spans[1].BackgroundKeys, []string{"text.findings"}) || spans[1].BackgroundBytes != len(calcBackground) {
		t.Errorf("span 应记录复用 key 与字节数: keys=%v bytes=%d want=%d",
			spans[1].BackgroundKeys, spans[1].BackgroundBytes, len(calcBackground))
	}
}

func TestBackgroundContextSortedDedupAndScoped(t *testing.T) {
	bb := newMemBackground()
	_ = bb.Write("r", "b.z", "不应注入", "calculator")
	_ = bb.Write("r", "a.z", "shared", "researcher")
	_ = bb.Write("r", "a.a", "shared", "researcher")
	_ = bb.Write("r", "a.m", "v1", "researcher")

	for i := 0; i < 10; i++ {
		text, keys, n := backgroundContext(bb, "r", []string{"a.a", "a.z", "a.m"})
		if n != len(text) || !sameSet(keys, []string{"a.a", "a.m", "a.z"}) {
			t.Fatalf("复用记录错误: text=%q keys=%v bytes=%d", text, keys, n)
		}
		if strings.Contains(text, "b.z") || strings.Contains(text, "不应注入") {
			t.Fatalf("非依赖 artifact 不应注入: %q", text)
		}
		if got := strings.Count(text, "[researcher]"); got != 2 {
			t.Fatalf("同 owner+value 多 key 应去重后只渲染一行: count=%d text=%q", got, text)
		}
		want := "[researcher] a.a: shared\n[researcher] a.m: v1\n"
		if text != want {
			t.Fatalf("排序输出不稳定: got=%q want=%q", text, want)
		}
	}
}

func TestMultiOutputsWriteAllKeys(t *testing.T) {
	bb := newMemBackground()
	sp := &specialist{Name: "calculator", Contract: mustContract(defaultContracts, "calculator")}
	writeSpecialistArtifacts(bb, "r", sp, "营收 12.8 亿元")
	for _, k := range []string{"numeric.metric", "numeric.growth"} {
		if a, ok := bb.Read("r", k); !ok || a.Value != "营收 12.8 亿元" || a.Owner != "calculator" {
			t.Errorf("多 Outputs 应逐项写入 %s: %+v ok=%v", k, a, ok)
		}
	}
	if _, legacy := bb.Read("r", "calculator.finding"); legacy {
		t.Error("已声明 Outputs 时不应写兜底 key")
	}
	// 多 key 同 evidence 只渲染一行，但 span 记录全部命中 key。
	text, keys, _ := backgroundContext(bb, "r", []string{"numeric.metric", "numeric.growth"})
	if strings.Count(text, "[calculator]") != 1 || !sameSet(keys, []string{"numeric.metric", "numeric.growth"}) {
		t.Errorf("多 key 去重与复用记录不符: text=%q keys=%v", text, keys)
	}
}

func TestFallbackKeyWhenNoOutputs(t *testing.T) {
	sp := &specialist{Name: "worker"}
	if got := artifactKeysForContract(sp.Contract, sp.Name); !sameSet(got, []string{"worker.finding"}) {
		t.Fatalf("无 Outputs 应退回生产者名 key: %v", got)
	}
	down := &specialist{Name: "down", Contract: RouteContract{Name: "down", DependsOn: []string{"worker"}}}
	got := upstreamArtifactKeys(down, []*specialist{sp}, nil)
	if !sameSet(got, []string{"worker.finding"}) {
		t.Fatalf("下游兜底读取 key 应与写入一致: %v", got)
	}
	bb := newMemBackground()
	writeSpecialistArtifacts(bb, "r", sp, "evidence")
	if a, ok := bb.Read("r", "worker.finding"); !ok || a.Value != "evidence" {
		t.Fatalf("兜底 key 写入失败: %+v ok=%v", a, ok)
	}
}
