package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// sharedBreakerRunConfig 构造跨 run 共享同一个 specialist / Breaker 的 runConfig，
// 用于验证熔断状态机的跨 run 语义（而非单 run 内的并发控制）。
func sharedBreakerRunConfig(threshold int, clock *time.Time,
	fn specialistFn) (*runConfig, *Breaker) {
	b := newBreaker(threshold, 10*time.Millisecond)
	b.now = func() time.Time { return *clock }
	specs := []*specialist{
		{Name: "calculator", Contract: mustContract(defaultContracts, "calculator"), Breaker: b},
	}
	rc := &runConfig{
		Contracts: defaultContracts, Background: newMemBackground(), Usage: &usageAccum{},
		MinConfidence: 0.6, SpecialistTimeout: time.Second,
		MaxSteps: 12, MaxPerExpert: 2, MaxSpecialistStep: 6,
		Specialist: fn,
		ReqCtx:     requestContext{Tenant: "default", Scopes: map[string]bool{}},
		specialists: specs,
	}
	rc.Route = func(ctx context.Context, req supRequest) (routeDecision, error) {
		return routeDecision{Specialists: []string{"calculator"}, Confidence: 0.9}, nil
	}
	return rc, b
}

func TestBreakerCrossRunShared(t *testing.T) {
	clock := time.Now()
	calls := 0
	fn := func(ctx context.Context, s *specialist, question, background string) (*expertResult, error) {
		calls++
		if calls <= 2 {
			return nil, fmt.Errorf("下游持续故障")
		}
		return &expertResult{Specialist: s.Name, Answer: "12.8", Evidence: "营收 12.8 亿元",
			Status: "ok", Confidence: 0.9}, nil
	}
	rc, b := sharedBreakerRunConfig(2, &clock, fn)

	for i := 1; i <= 2; i++ {
		if _, _, err := run(context.Background(), rc, fmt.Sprintf("cr-%d", i), "营收多少"); err != nil {
			t.Fatal(err)
		}
	}
	if b.State() != breakerOpen {
		t.Fatalf("跨 run 连续失败 2 次应打开熔断: state=%v", b.State())
	}

	// 第 3 次 run：冷却期内应短路，不调用专家实现。
	reply, _, err := run(context.Background(), rc, "cr-3", "营收多少")
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || len(reply.Degraded) == 0 || len(reply.Evidence) > 0 {
		t.Fatalf("熔断打开后应短路降级: calls=%d reply=%+v", calls, reply)
	}

	// 冷却到期后允许 1 次探测，成功后跨 run 复位。
	clock = clock.Add(30 * time.Millisecond)
	if _, _, err := run(context.Background(), rc, "cr-4", "营收多少"); err != nil {
		t.Fatal(err)
	}
	if calls != 3 || b.State() != breakerClosed {
		t.Fatalf("探测成功应复位: calls=%d state=%v", calls, b.State())
	}
}

func TestBreakerProbePanicReleasesInFlight(t *testing.T) {
	clock := time.Now()
	calls := 0
	fn := func(ctx context.Context, s *specialist, question, background string) (*expertResult, error) {
		calls++
		switch calls {
		case 1:
			return nil, fmt.Errorf("首次故障打开熔断")
		case 2:
			panic("探测中专家 panic")
		default:
			return &expertResult{Specialist: s.Name, Answer: "ok", Evidence: "营收 12.8",
				Status: "ok", Confidence: 0.9}, nil
		}
	}
	rc, b := sharedBreakerRunConfig(1, &clock, fn)

	if _, _, err := run(context.Background(), rc, "pp-1", "营收多少"); err != nil {
		t.Fatal(err)
	}
	if b.State() != breakerOpen {
		t.Fatal("首次失败应打开熔断")
	}

	clock = clock.Add(30 * time.Millisecond)
	if _, _, err := run(context.Background(), rc, "pp-2", "营收多少"); err != nil {
		t.Fatalf("panic 应转降级而非崩溃: %v", err)
	}
	if b.State() != breakerOpen || b.probeInFlight {
		t.Fatalf("panic 后应释放探测位并回 open: state=%v inFlight=%v", b.State(), b.probeInFlight)
	}

	clock = clock.Add(30 * time.Millisecond)
	if _, _, err := run(context.Background(), rc, "pp-3", "营收多少"); err != nil {
		t.Fatal(err)
	}
	if calls != 3 || b.State() != breakerClosed {
		t.Fatalf("探测位未泄漏时应允许再次探测并复位: calls=%d state=%v", calls, b.State())
	}
}

func TestRunRejectsUnassembledBreaker(t *testing.T) {
	clock := time.Now()
	rc, _ := sharedBreakerRunConfig(1, &clock,
		func(ctx context.Context, s *specialist, question, background string) (*expertResult, error) {
			return &expertResult{Specialist: s.Name, Status: "ok", Evidence: "x"}, nil
		})
	rc.specialists[0].Breaker = nil
	_, _, err := run(context.Background(), rc, "no-breaker", "营收多少")
	if err == nil || !strings.Contains(err.Error(), "calculator") {
		t.Fatalf("缺少组装期 Breaker 应 fail-fast 并指出专家名: %v", err)
	}
}
