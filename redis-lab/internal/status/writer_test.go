package status

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"redislab/internal/model"
)

// fakeStateStore 记录每次写入的状态条数与内容，验证批量合并效果。
type fakeStateStore struct {
	mu       sync.Mutex
	batches  [][]model.DeviceState
	failNext bool
}

func (f *fakeStateStore) UpsertStates(states []model.DeviceState) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNext {
		f.failNext = false
		return fmt.Errorf("模拟 DB 瞬时故障")
	}
	cp := make([]model.DeviceState, len(states))
	copy(cp, states)
	f.batches = append(f.batches, cp)
	return nil
}

func (f *fakeStateStore) totalWrites() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, b := range f.batches {
		n += len(b)
	}
	return n
}

func TestWriter_ReportAndLatest(t *testing.T) {
	ctx := context.Background()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	w := NewWriter(rdb)

	st := model.DeviceState{DeviceID: "d1", Status: "online", Value: "25.6", Timestamp: 1000}
	if err := w.Report(ctx, st); err != nil {
		t.Fatalf("上报失败: %v", err)
	}
	got, err := w.Latest(ctx, "d1")
	if err != nil || got.Status != "online" || got.Value != "25.6" {
		t.Fatalf("最新状态读取失败: got=%+v err=%v", got, err)
	}
}

func TestWorker_BatchMergeSameDevice(t *testing.T) {
	ctx := context.Background()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	w := NewWriter(rdb)
	store := &fakeStateStore{}
	worker := NewWorker(rdb, store, "c1", 100, 0)

	// 同一设备上报 3 次，时间戳递增 → 合并后只应写库 1 条（最新那条）
	base := int64(1000)
	for i := 0; i < 3; i++ {
		_ = w.Report(ctx, model.DeviceState{
			DeviceID: "d1", Status: "online", Value: fmt.Sprintf("v%d", i), Timestamp: base + int64(i),
		})
	}
	// 另一台设备 1 条
	_ = w.Report(ctx, model.DeviceState{DeviceID: "d2", Status: "alarm", Value: "high", Timestamp: 1001})

	if err := worker.drainOnce(ctx); err != nil {
		t.Fatalf("批量落库失败: %v", err)
	}
	if got := store.totalWrites(); got != 2 {
		t.Fatalf("4 次上报应合并为 2 次写入(d1,d2), got %d", got)
	}
	// 校验 d1 保留的是最新值
	found := false
	for _, b := range store.batches {
		for _, s := range b {
			if s.DeviceID == "d1" {
				if s.Value != "v2" {
					t.Fatalf("d1 应保留最新状态 v2, got %s", s.Value)
				}
				found = true
			}
		}
	}
	if !found {
		t.Fatal("未找到 d1 的写入记录")
	}
}

func TestWorker_FailureKeepsMessageInPEL(t *testing.T) {
	ctx := context.Background()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	w := NewWriter(rdb)
	store := &fakeStateStore{failNext: true}
	worker := NewWorker(rdb, store, "c1", 100, 0)

	_ = w.Report(ctx, model.DeviceState{DeviceID: "d1", Status: "online", Value: "1", Timestamp: 1000})

	// 第一次批量写库失败：不 ACK，消息应留在 PEL
	if err := worker.drainOnce(ctx); err == nil {
		t.Fatal("DB 故障时 drainOnce 应返回错误")
	}
	pending, err := PendingCount(ctx, rdb)
	if err != nil {
		t.Fatalf("查询 PEL 失败: %v", err)
	}
	if pending != 1 {
		t.Fatalf("失败消息应留在 PEL 等待重试, got %d", pending)
	}

	// 第二次重试成功：ACK 后 PEL 清空
	if err := worker.drainOnce(ctx); err != nil {
		t.Fatalf("重试失败: %v", err)
	}
	pending, _ = PendingCount(ctx, rdb)
	if pending != 0 {
		t.Fatalf("成功后 PEL 应清空, got %d", pending)
	}
}

func TestMergeLatest_OutOfOrder(t *testing.T) {
	// 乱序到达：旧状态后到也不应覆盖新状态
	msgs := []redis.XMessage{
		{Values: map[string]any{"data": `{"device_id":"d1","status":"online","value":"new","timestamp":2000}`}},
		{Values: map[string]any{"data": `{"device_id":"d1","status":"offline","value":"old","timestamp":1000}`}},
	}
	got := mergeLatest(msgs)
	if len(got) != 1 || got["d1"].Value != "new" {
		t.Fatalf("应保留 timestamp 最大的状态, got %+v", got)
	}
}
