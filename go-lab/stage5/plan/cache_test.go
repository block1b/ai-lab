package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
)

func TestCacheKeyCanonical(t *testing.T) {
	a := cacheKey("get_metric", `{"year":2024,"metric":"revenue"}`)
	b := cacheKey("get_metric", `{"metric":"revenue","year":2024}`)
	if a != b {
		t.Fatalf("参数顺序不同应得同一 key: %s vs %s", a, b)
	}
	if cacheKey("get_metric", `{}`) == cacheKey("rag_search", `{}`) {
		t.Fatal("不同工具不应共用 key")
	}
	if len(a) <= len(cachePrefix) {
		t.Fatal("key 应带命名空间前缀与哈希")
	}
}

func TestMemCacheTTLAndLRU(t *testing.T) {
	now := time.Now()
	m := newMemCache(2)
	m.now = func() time.Time { return now }
	ctx := context.Background()
	m.Set(ctx, "k1", "v1", time.Minute)
	m.Set(ctx, "k2", "v2", time.Minute)
	if v, ok := m.Get(ctx, "k1"); !ok || v != "v1" {
		t.Fatalf("k1 应命中: %q %v", v, ok)
	}
	m.Set(ctx, "k3", "v3", time.Minute) // 淘汰最久未用的 k2
	if _, ok := m.Get(ctx, "k2"); ok {
		t.Fatal("LRU 超出容量应淘汰 k2")
	}
	if v, ok := m.Get(ctx, "k3"); !ok || v != "v3" {
		t.Fatal("k3 应在缓存中")
	}
	// 时间推进到过期
	now = now.Add(2 * time.Minute)
	if _, ok := m.Get(ctx, "k3"); ok {
		t.Fatal("过期条目应失效")
	}
}

func TestMemCacheConcurrent(t *testing.T) {
	m := newMemCache(64)
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			k := string(rune('a' + i%26))
			m.Set(ctx, k, k, time.Minute)
			_, _ = m.Get(ctx, k)
		}(i)
	}
	wg.Wait()
}

func TestRedisCacheWithMiniRedis(t *testing.T) {
	srv := miniredis.RunT(t)
	c, err := newRedisCache(srv.Addr(), "", 0)
	if err != nil {
		t.Fatalf("连接 miniredis 失败: %v", err)
	}
	defer c.Close()
	ctx := context.Background()
	if _, ok := c.Get(ctx, "miss"); ok {
		t.Fatal("不存在 key 应 miss")
	}
	c.Set(ctx, "hit", "value", time.Minute)
	if v, ok := c.Get(ctx, "hit"); !ok || v != "value" {
		t.Fatalf("Redis 读写失败: %q %v", v, ok)
	}
	srv.FastForward(2 * time.Minute)
	if _, ok := c.Get(ctx, "hit"); ok {
		t.Fatal("TTL 到期后应 miss")
	}
}

func TestCacheableWhitelist(t *testing.T) {
	if !cacheableTool("get_metric", nil) {
		t.Fatal("nil 白名单应全部可缓存")
	}
	if cacheableTool("rag_search", map[string]bool{"get_metric": true}) {
		t.Fatal("白名单外的工具不应缓存")
	}
}
