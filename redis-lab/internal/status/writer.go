// Package status 场景2：设备状态高频上报 → 批量合并落库（Write-Behind 变体）。
//
// 架构（面试讲这个）：
//   设备上报 → XADD 写 Redis Stream（快，O(1)，内存）
//            → worker 用消费组 XREADGROUP 批量读（一次读 N 条）
//            → 按 device_id 合并：同一设备只保留 timestamp 最新的状态
//            → 一次 SQL 批量 upsert 写 MySQL
//            → XACK 确认，删掉已处理消息
//
// 为什么这样设计：
//   1. 削峰：2 万台设备高频上报，直接写 DB 会打爆连接池；Redis 抗住写入洪峰
//   2. 合并：一个设备 1 秒内上报 10 次，只需写库 1 次（最后一次状态）
//   3. 可靠：Stream 持久化 + AOF；未 XACK 的消息在 PEL 里，
//      worker 重启后先用 "0" 读自己的 PEL 重试（或用 XAUTOCLAIM 认领其他消费者的）
package status

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"redislab/internal/model"
)

// StateStore 是 worker 需要的落库能力（消费者定义接口）。
// *db.Store 天然实现；单测可注入假实现验证批量合并次数。
type StateStore interface {
	UpsertStates(states []model.DeviceState) error
}

const (
	streamKey = "stream:device:state" // 状态上报流
	groupName = "db-writer"           // 消费组名
	hashKey   = "dev:state:latest"    // 最新状态 Hash（供快速查询，非落库路径）
)

// Writer 状态写入端：设备上报时调用，只写 Redis，不碰 DB。
type Writer struct {
	rdb *redis.Client
}

func NewWriter(rdb *redis.Client) *Writer {
	// 容错创建消费组：已存在时 MKSTREAM + IGNEXIST 语义
	rdb.XGroupCreateMkStream(context.Background(), streamKey, groupName, "0").Err()
	return &Writer{rdb: rdb}
}

// Report 上报一条状态：XADD 到 Stream + 更新最新状态 Hash。
// 返回快（只写内存），是高频路径。
func (w *Writer) Report(ctx context.Context, st model.DeviceState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	// XADD：追加到流，ID 由 Redis 生成（时间戳+序号）
	if err := w.rdb.XAdd(ctx, &redis.XAddArgs{
		Stream: streamKey,
		Values: map[string]any{"data": string(b)},
	}).Err(); err != nil {
		return err
	}
	// HSET：维护"每个设备最新状态"，供实时查询（O(1)）
	return w.rdb.HSet(ctx, hashKey, st.DeviceID, string(b)).Err()
}

// Latest 从 Hash 读某设备最新状态（实时看板用，不查 DB）。
func (w *Writer) Latest(ctx context.Context, deviceID string) (model.DeviceState, error) {
	val, err := w.rdb.HGet(ctx, hashKey, deviceID).Result()
	if err != nil {
		return model.DeviceState{}, err
	}
	var st model.DeviceState
	err = json.Unmarshal([]byte(val), &st)
	return st, err
}

// Worker 后台消费者：批量读 Stream → 合并 → 批量写 DB → ACK。
type Worker struct {
	rdb      *redis.Client
	store    StateStore
	consumer string   // 消费者名（同组多个 worker 用不同名）
	batch    int      // 每批条数
	interval time.Duration
	stopOnce sync.Once
	stopCh   chan struct{}
}

func NewWorker(rdb *redis.Client, store StateStore, consumer string, batch int, interval time.Duration) *Worker {
	if batch <= 0 {
		batch = 100
	}
	if interval <= 0 {
		interval = 200 * time.Millisecond
	}
	return &Worker{
		rdb: rdb, store: store, consumer: consumer,
		batch: batch, interval: interval, stopCh: make(chan struct{}),
	}
}

// Run 启动消费循环，阻塞直到 Stop()。
func (w *Worker) Run(ctx context.Context) error {
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-w.stopCh:
			return nil
		case <-ticker.C:
			if err := w.drainOnce(ctx); err != nil {
				// 单批失败不退出：消息留在 PEL 里，下轮/重启后重投
				fmt.Printf("[worker %s] 本批失败（将重试）: %v\n", w.consumer, err)
			}
		}
	}
}

func (w *Worker) Stop() { w.stopOnce.Do(func() { close(w.stopCh) }) }

// DrainOnce 处理一批消息（Run 内部调用，也供 demo/测试手动触发）。
// 返回 error 时不 ACK，消息留在 PEL 等待重试。
func (w *Worker) DrainOnce(ctx context.Context) error { return w.drainOnce(ctx) }

// drainOnce 处理一批消息。返回 error 时不 ACK，消息留在 PEL 等待重试。
//
// 关键：先读 PEL 里本消费者未确认的消息（XREADGROUP 用 "0"），
// 没有积压再读新消息（用 ">"）。如果只读 ">"，
// 失败的消息会永远躺在 PEL 里不被重试——这是消费组最容易踩的坑。
func (w *Worker) drainOnce(ctx context.Context) error {
	messages, err := w.read(ctx, "0") // 先重试自己的 PEL
	if err != nil {
		return err
	}
	if len(messages) == 0 {
		messages, err = w.read(ctx, ">") // 再读新消息
		if err != nil {
			return err
		}
	}
	if len(messages) == 0 {
		return nil
	}

	ids := make([]string, 0, len(messages))
	for _, m := range messages {
		ids = append(ids, m.ID)
	}

	// 合并：同 device_id 只保留 timestamp 最大的那条 → 这就是"批量合并"的收益
	merged := mergeLatest(messages)
	states := make([]model.DeviceState, 0, len(merged))
	for _, st := range merged {
		states = append(states, st)
	}

	// 一次批量写库（1 次 SQL 往返，而非 N 次）
	if err := w.store.UpsertStates(states); err != nil {
		return err
	}

	// 写库成功才 XACK，保证至少一次投递语义
	if err := w.rdb.XAck(ctx, streamKey, groupName, ids...).Err(); err != nil {
		return err
	}
	return nil
}

// read 从消费组读一批；start="0" 读 PEL 旧消息，">" 读新消息。
func (w *Worker) read(ctx context.Context, start string) ([]redis.XMessage, error) {
	res, err := w.rdb.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group:    groupName,
		Consumer: w.consumer,
		Streams:  []string{streamKey, start},
		Count:    int64(w.batch),
		Block:    0,
	}).Result()
	if err == redis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var msgs []redis.XMessage
	for _, s := range res {
		msgs = append(msgs, s.Messages...)
	}
	return msgs, nil
}

// mergeLatest 按 device_id 合并，保留 timestamp 最大者。
// 用一个 helper 而不是直接覆盖，保证乱序消息也不会把新状态覆盖成旧的。
func mergeLatest(msgs []redis.XMessage) map[string]model.DeviceState {
	out := make(map[string]model.DeviceState)
	for _, m := range msgs {
		raw, ok := m.Values["data"].(string)
		if !ok {
			continue
		}
		var st model.DeviceState
		if err := json.Unmarshal([]byte(raw), &st); err != nil {
			continue
		}
		old, exists := out[st.DeviceID]
		if !exists || st.Timestamp >= old.Timestamp {
			out[st.DeviceID] = st
		}
	}
	return out
}

// PendingCount 返回消费组 PEL（待确认）消息数——监控积压的关键指标。
func PendingCount(ctx context.Context, rdb *redis.Client) (int64, error) {
	info, err := rdb.XPending(ctx, streamKey, groupName).Result()
	if err != nil {
		return 0, err
	}
	return info.Count, nil
}
