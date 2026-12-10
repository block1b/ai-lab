// Package cache 场景1：设备基本信息的旁路缓存（Cache-Aside）。
//
// 核心策略（面试必背）：
//   读：先查 Redis → 命中返回；未命中回源 MySQL → 回填 Redis（带 TTL）→ 返回
//   写：先更新 MySQL → 成功后再删除缓存（不是更新缓存！）
//
// 为什么「删缓存」而不是「更新缓存」：
//   1. 懒计算：写多读少时，更新缓存可能白做（写了没人读）
//   2. 避免并发写乱序：两个线程更新 DB 的顺序和写缓存的顺序可能不一致，
//      导致缓存是旧值、DB 是新值；删除则下次读必然回源拿最新
//
// 为什么「先更新 DB 再删缓存」而不是反过来：
//   先删缓存再更新 DB 的窗口期，并发读会把旧 DB 值回填进缓存，
//   之后 DB 更新完，缓存里却是旧值 → 脏数据持续到 TTL 过期。
package cache

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"redislab/internal/lock"
	"redislab/internal/model"
)

// DeviceStore 是缓存层需要的 DB 能力（消费者定义接口，Go 的依赖倒置）。
// *db.Store 天然实现它；单测时可注入轻量实现，不需要真连 MySQL。
type DeviceStore interface {
	GetDevice(id string) (model.Device, error)
	UpdateDevice(dev model.Device) error
}

const (
	keyPrefix   = "dev:info:"   // Redis key 命名规范：业务:类型:id
	nullValue   = "-"           // 空值哨兵：防止缓存穿透
	nullTTL     = 60 * time.Second
	baseTTL     = 5 * time.Minute
	ttlJitter   = 60 * time.Second // TTL 随机抖动，防雪崩
	lockTTL     = 3 * time.Second  // 击穿保护锁的过期时间
	lockPrefix  = "lock:dev:info:"
)

// DeviceCache 设备信息缓存。
type DeviceCache struct {
	rdb *redis.Client
	store DeviceStore
	// singleflight：进程内合并同一 key 的并发回源请求（防击穿第一道）
	// 分布式部署时还需要 Redis 分布式锁（见 loadWithLock）
	group singleflightGroup
}

type singleflightGroup struct {
	mu sync.Mutex
	m  map[string]*call
}
type call struct {
	wg  sync.WaitGroup
	val string
	err error
}

func (g *singleflightGroup) Do(key string, fn func() (string, error)) (string, error) {
	g.mu.Lock()
	if g.m == nil {
		g.m = make(map[string]*call)
	}
	if c, ok := g.m[key]; ok {
		g.mu.Unlock()
		c.wg.Wait()
		return c.val, c.err
	}
	c := &call{}
	c.wg.Add(1)
	g.m[key] = c
	g.mu.Unlock()

	c.val, c.err = fn()
	c.wg.Done()

	g.mu.Lock()
	delete(g.m, key)
	g.mu.Unlock()
	return c.val, c.err
}

func NewDeviceCache(rdb *redis.Client, store DeviceStore) *DeviceCache {
	return &DeviceCache{rdb: rdb, store: store}
}

// Get 读缓存。返回 (设备, 是否来自缓存, error)。
// 面试点：命中率统计、穿透/击穿/雪崩防护都在这一条路径里。
func (c *DeviceCache) Get(ctx context.Context, id string) (model.Device, bool, error) {
	key := keyPrefix + id
	// 1) 查缓存
	val, err := c.rdb.Get(ctx, key).Result()
	if err == nil {
		if val == nullValue { // 空值哨兵：命中"确定不存在"
			return model.Device{}, false, fmt.Errorf("device %s not found (cached null)", id)
		}
		var dev model.Device
		if err := json.Unmarshal([]byte(val), &dev); err != nil {
			return model.Device{}, false, fmt.Errorf("缓存数据损坏: %w", err)
		}
		return dev, true, nil // true = 来自缓存
	}
	if err != redis.Nil {
		return model.Device{}, false, err // Redis 真故障，向上抛
	}

	// 2) 未命中，回源（singleflight 合并并发请求 + 分布式锁兜底）
	val, err = c.group.Do(key, func() (string, error) {
		return c.loadWithLock(ctx, id)
	})
	if err != nil {
		return model.Device{}, false, err
	}
	if val == nullValue {
		return model.Device{}, false, fmt.Errorf("device %s not found", id)
	}
	var dev model.Device
	if err := json.Unmarshal([]byte(val), &dev); err != nil {
		return model.Device{}, false, err
	}
	return dev, false, nil // false = 来自 DB
}

// loadWithLock 拿分布式锁再回源，防止缓存击穿（热点 key 过期瞬间大量请求打穿 DB）。
func (c *DeviceCache) loadWithLock(ctx context.Context, id string) (string, error) {
	key := keyPrefix + id
	lockKey := lockPrefix + id

	// 单条 SET NX EX 加锁，value 是随机 token。
	// 只有拿到锁的 goroutine 去查 DB；用锁包而非裸 DEL，避免误删他人锁。
	lk, got, err := lock.Acquire(ctx, c.rdb, lockKey, lockTTL)
	if err != nil {
		return "", err
	}
	if !got {
		// 没拿到锁：自旋等一小会儿，再读一次缓存（别人可能已回填）
		for i := 0; i < 20; i++ {
			time.Sleep(10 * time.Millisecond)
			v, e := c.rdb.Get(ctx, key).Result()
			if e == nil {
				return v, nil
			}
		}
		return "", fmt.Errorf("等待缓存回填超时: %s", id)
	}
	// Lua 脚本内"比对 token + 删除"原子完成：锁若已过期、被他人拿走，这里不会误删。
	defer func() { _, _ = lk.Unlock(ctx) }()

	dev, err := c.store.GetDevice(id)
	if err != nil {
		// 穿透保护：DB 也没有 → 写空值哨兵 + 短 TTL
		_ = c.rdb.Set(ctx, key, nullValue, nullTTL)
		return nullValue, nil
	}
	b, err := json.Marshal(dev)
	if err != nil {
		return "", err
	}
	// TTL 加随机抖动：避免大量 key 同一时刻过期引发雪崩
	ttl := baseTTL + time.Duration(rand.Int63n(int64(ttlJitter)))
	if err := c.rdb.Set(ctx, key, b, ttl).Err(); err != nil {
		return "", err
	}
	return string(b), nil
}

// Update 写路径：先更新 DB，成功后删除缓存。
// 面试点：这里是"最终一致性"，删除失败需要重试（生产用 binlog 订阅/MQ 兜底）。
func (c *DeviceCache) Update(ctx context.Context, dev model.Device) error {
	if err := c.store.UpdateDevice(dev); err != nil {
		return fmt.Errorf("更新 DB 失败: %w", err)
	}
	// 先更新 DB 再删缓存；删失败不回滚 DB，但要记录并重试
	if err := c.rdb.Del(ctx, keyPrefix+dev.ID).Err(); err != nil {
		return fmt.Errorf("DB 已更新但删除缓存失败，需要重试: %w", err)
	}
	return nil
}

// Invalidate 只删缓存（供外部补偿用）。
func (c *DeviceCache) Invalidate(ctx context.Context, id string) error {
	return c.rdb.Del(ctx, keyPrefix+id).Err()
}
