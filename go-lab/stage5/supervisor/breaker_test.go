package main

import (
	"errors"
	"sync"
	"testing"
	"time"
)

func TestBreakerStateMachine(t *testing.T) {
	b := newBreaker(3, 100*time.Millisecond)
	clock := time.Now()
	b.now = func() time.Time { return clock }

	if b.State() != breakerClosed || !b.Allow() {
		t.Fatal("初始应 closed 且放行")
	}
	b.Record(errors.New("e1"))
	b.Record(errors.New("e2"))
	if b.State() != breakerClosed {
		t.Fatal("未达阈值不应打开")
	}
	b.Record(errors.New("e3"))
	if b.State() != breakerOpen || b.Allow() {
		t.Fatal("达阈值应打开且拒绝")
	}
	clock = clock.Add(50 * time.Millisecond)
	if b.Allow() {
		t.Fatal("冷却未到不应放行")
	}
	clock = clock.Add(60 * time.Millisecond)
	if !b.Allow() || b.State() != breakerHalfOpen {
		t.Fatal("冷却到期应 half-open 放行一次")
	}
	b.Record(nil)
	if b.State() != breakerClosed {
		t.Fatal("half-open 成功应复位 closed")
	}
}

func TestBreakerHalfOpenFailure(t *testing.T) {
	b := newBreaker(1, 10*time.Millisecond)
	clock := time.Now()
	b.now = func() time.Time { return clock }
	b.Record(errors.New("e"))
	clock = clock.Add(20 * time.Millisecond)
	b.Allow() // 进入 half-open
	b.Record(errors.New("again"))
	if b.State() != breakerOpen {
		t.Fatal("half-open 探测失败应立刻回 open")
	}
}

func TestBreakerSuccessResetsFailures(t *testing.T) {
	b := newBreaker(3, time.Second)
	b.Record(errors.New("e"))
	b.Record(errors.New("e"))
	b.Record(nil) // 成功清零
	b.Record(errors.New("e"))
	if b.State() != breakerClosed {
		t.Fatal("成功应清零失败计数，不误开")
	}
}

func TestBreakerHalfOpenSingleProbe(t *testing.T) {
	b := newBreaker(1, 10*time.Millisecond)
	clock := time.Now()
	b.now = func() time.Time { return clock }
	b.Record(errors.New("e"))
	clock = clock.Add(20 * time.Millisecond)

	const n = 16
	allowed := make([]bool, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			allowed[idx] = b.Allow()
		}(i)
	}
	wg.Wait()
	count := 0
	for _, ok := range allowed {
		if ok {
			count++
		}
	}
	if count != 1 || b.State() != breakerHalfOpen {
		t.Fatalf("half-open 并发应恰好放行 1 个探测: allowed=%d state=%v", count, b.State())
	}
	if b.Allow() {
		t.Fatal("探测未 Record 时不应再放行")
	}
	b.Record(nil)
	if b.State() != breakerClosed {
		t.Fatalf("探测成功应复位 closed: %v", b.State())
	}
	if !b.Allow() {
		t.Fatal("复位后应恢复放行")
	}
}

func TestBreakerProbeFailureResetsInFlight(t *testing.T) {
	b := newBreaker(1, 10*time.Millisecond)
	clock := time.Now()
	b.now = func() time.Time { return clock }
	b.Record(errors.New("e"))
	clock = clock.Add(20 * time.Millisecond)
	if !b.Allow() || b.Allow() {
		t.Fatal("首次放行后探测在途应拒绝第二次")
	}
	b.Record(errors.New("probe failed"))
	if b.State() != breakerOpen || !b.openedAt.Equal(clock) {
		t.Fatalf("探测失败应回 open 并重置冷却起点: state=%v openedAt=%v", b.State(), b.openedAt)
	}
	clock = clock.Add(20 * time.Millisecond)
	if !b.Allow() {
		t.Fatal("重新冷却到期后应允许新探测")
	}
	b.Record(nil)
	if b.State() != breakerClosed {
		t.Fatalf("新探测成功应复位 closed: %v", b.State())
	}
}

func TestDegradedResult(t *testing.T) {
	r := degradedResult("calc", "timeout")
	if r.Status != "unavailable" || r.Confidence != 0 || r.Evidence != "" {
		t.Fatalf("降级结果字段错误: %+v", r)
	}
	if !containsSub(r.Note, "calc") || !containsSub(r.Note, "timeout") {
		t.Errorf("降级说明应含专家名与原因: %s", r.Note)
	}
}
