// plan/cache.go — 工具结果缓存：内存 LRU（离线/单测）与 Redis（生产）两种实现。
//
// 与断点（CheckpointStore）的职责不同：
//   - Cache：工具级结果复用，跨 run 共享，可丢（丢了只是多算一次），key = 工具名 + 规范化参数
//   - Checkpoint：run 级状态，决定续跑正确性，不能丢
//
// 缓存语义：只缓存确定性只读工具的成功结果；错误结果不缓存；缓存故障一律降级为 miss，
// 绝不中断主流程（cache aside，缓存是加速项不是依赖项）。
package main

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// ToolCache 工具结果缓存。Get 未命中返回 ("", false)；实现内部吞掉自身错误。
type ToolCache interface {
	Get(ctx context.Context, key string) (string, bool)
	Set(ctx context.Context, key, value string, ttl time.Duration)
	Close() error
}

// cacheKey 把工具名 + 参数 JSON 规范化后哈希，避免字段顺序/空格造成同参不同 key。
// prefix 便于在 Redis 里按命名空间扫描与清理。
const cachePrefix = "agent:plan:tool:"

func cacheKey(tool, args string) string {
	var v any
	canonical := args
	if json.Unmarshal([]byte(args), &v) == nil {
		if b, err := json.Marshal(v); err == nil {
			canonical = string(b) // map 按 key 排序，顺序稳定
		}
	}
	sum := sha256.Sum256([]byte(tool + "\x00" + canonical))
	return cachePrefix + hex.EncodeToString(sum[:])
}

// ── 内存实现：线程安全 LRU + TTL，离线自测与无 Redis 场景 ──────────

type cacheEntry struct {
	key   string
	value string
	exp   time.Time
}

type memCache struct {
	mu      sync.Mutex
	ll      *list.List
	idx     map[string]*list.Element
	maxKeys int
	now     func() time.Time
}

func newMemCache(maxKeys int) *memCache {
	if maxKeys <= 0 {
		maxKeys = 1024
	}
	return &memCache{ll: list.New(), idx: make(map[string]*list.Element), maxKeys: maxKeys, now: time.Now}
}

func (m *memCache) Get(_ context.Context, key string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	el, ok := m.idx[key]
	if !ok {
		return "", false
	}
	e := el.Value.(*cacheEntry)
	if m.now().After(e.exp) {
		m.ll.Remove(el)
		delete(m.idx, key)
		return "", false
	}
	m.ll.MoveToFront(el)
	return e.value, true
}

func (m *memCache) Set(_ context.Context, key, value string, ttl time.Duration) {
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if el, ok := m.idx[key]; ok {
		e := el.Value.(*cacheEntry)
		e.value, e.exp = value, m.now().Add(ttl)
		m.ll.MoveToFront(el)
		return
	}
	e := &cacheEntry{key: key, value: value, exp: m.now().Add(ttl)}
	m.idx[key] = m.ll.PushFront(e)
	for m.ll.Len() > m.maxKeys {
		old := m.ll.Back()
		if old == nil {
			break
		}
		delete(m.idx, old.Value.(*cacheEntry).key)
		m.ll.Remove(old)
	}
}

func (m *memCache) Close() error { return nil }

// ── Redis 实现：go-redis v9，命名空间由 cacheKey 内置 ─────────────

type redisCache struct {
	client *redis.Client
}

// newRedisCache 建立连接并 Ping 验证；失败直接返回，由调用方决定是否降级。
func newRedisCache(addr, password string, db int) (*redisCache, error) {
	c := redis.NewClient(&redis.Options{Addr: addr, Password: password, DB: db})
	if err := c.Ping(context.Background()).Err(); err != nil {
		_ = c.Close()
		return nil, err
	}
	return &redisCache{client: c}, nil
}

func (r *redisCache) Get(ctx context.Context, key string) (string, bool) {
	v, err := r.client.Get(ctx, key).Result()
	if err != nil { // redis.Nil 与普通故障都当 miss
		return "", false
	}
	return v, true
}

func (r *redisCache) Set(ctx context.Context, key, value string, ttl time.Duration) {
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	_ = r.client.Set(ctx, key, value, ttl).Err()
}

func (r *redisCache) Close() error { return r.client.Close() }

// cacheableTool 白名单：nil 表示全部可缓存；非 nil 时仅名单内工具缓存。
// 生产建议只放确定性只读工具（查询、计算），写操作与外部副作用工具绝不入缓存。
func cacheableTool(name string, allow map[string]bool) bool {
	if allow == nil {
		return true
	}
	return allow[strings.TrimSpace(name)]
}
