package main

import (
	"errors"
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

func TestDegradedResult(t *testing.T) {
	r := degradedResult("calc", "timeout")
	if r.Status != "unavailable" || r.Confidence != 0 || r.Evidence != "" {
		t.Fatalf("降级结果字段错误: %+v", r)
	}
	if !containsSub(r.Note, "calc") || !containsSub(r.Note, "timeout") {
		t.Errorf("降级说明应含专家名与原因: %s", r.Note)
	}
}
