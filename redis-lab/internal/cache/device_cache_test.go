package cache

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"redislab/internal/model"
)

// fakeStore 假 DB：统计回源次数，验证缓存确实挡住了 DB 查询。
type fakeStore struct {
	mu     sync.Mutex
	data   map[string]model.Device
	reads  int64
	writes int64
}

func (f *fakeStore) GetDevice(id string) (model.Device, error) {
	atomic.AddInt64(&f.reads, 1)
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.data[id]
	if !ok {
		return model.Device{}, fmt.Errorf("not found")
	}
	return d, nil
}

func (f *fakeStore) UpdateDevice(dev model.Device) error {
	atomic.AddInt64(&f.writes, 1)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.data[dev.ID] = dev
	return nil
}

func setup(t *testing.T) (*DeviceCache, *fakeStore, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t) // 内存 Redis，无需真实服务
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	store := &fakeStore{data: map[string]model.Device{
		"d1": {ID: "d1", Name: "传感器-01", Model: "X100", TenantID: "t1", Version: 1},
	}}
	return NewDeviceCache(rdb, store), store, mr
}

func TestCacheAside_ReadHitMissAndUpdate(t *testing.T) {
	ctx := context.Background()
	c, store, mr := setup(t)

	// 1) 首次读：未命中 → 回源 DB → 回填缓存
	d, fromCache, err := c.Get(ctx, "d1")
	if err != nil || fromCache || d.Name != "传感器-01" {
		t.Fatalf("首次读失败: dev=%+v cache=%v err=%v", d, fromCache, err)
	}
	if got := atomic.LoadInt64(&store.reads); got != 1 {
		t.Fatalf("首次读应回源 1 次, got %d", got)
	}
	if _, err := mr.Get(keyPrefix + "d1"); err != nil {
		t.Fatalf("缓存未回填: %v", err)
	}

	// 2) 再次读：命中缓存，不应再查 DB
	_, fromCache, err = c.Get(ctx, "d1")
	if err != nil || !fromCache {
		t.Fatalf("二次读应命中缓存: cache=%v err=%v", fromCache, err)
	}
	if got := atomic.LoadInt64(&store.reads); got != 1 {
		t.Fatalf("命中缓存后 DB 读次数应仍为 1, got %d", got)
	}

	// 3) 更新：先写 DB 再删缓存
	newDev := model.Device{ID: "d1", Name: "传感器-01-改", Model: "X200", TenantID: "t1", Version: 2}
	if err := c.Update(ctx, newDev); err != nil {
		t.Fatalf("更新失败: %v", err)
	}
	if _, err := mr.Get(keyPrefix + "d1"); err == nil {
		t.Fatal("更新后缓存应被删除")
	}

	// 4) 更新后再读：回源拿到新值
	d, fromCache, err = c.Get(ctx, "d1")
	if err != nil || fromCache || d.Name != "传感器-01-改" {
		t.Fatalf("更新后读失败: dev=%+v cache=%v err=%v", d, fromCache, err)
	}
}

func TestCacheAside_NullValuePreventsPenetration(t *testing.T) {
	ctx := context.Background()
	c, store, mr := setup(t)

	// 查询不存在的设备：DB 查不到 → 写空值哨兵 → 再查不再回源
	if _, _, err := c.Get(ctx, "not-exist"); err == nil {
		t.Fatal("不存在的设备应返回错误")
	}
	before := atomic.LoadInt64(&store.reads)
	if _, _, err := c.Get(ctx, "not-exist"); err == nil {
		t.Fatal("空值查询应返回错误")
	}
	if after := atomic.LoadInt64(&store.reads); after != before {
		t.Fatalf("空值应防穿透，DB 读次数不应增加: before=%d after=%d", before, after)
	}
	if v, err := mr.Get(keyPrefix + "not-exist"); err != nil || v != nullValue {
		t.Fatalf("空值哨兵未写入: v=%q err=%v", v, err)
	}
}

func TestCacheAside_ConcurrentMissSingleflight(t *testing.T) {
	ctx := context.Background()
	c, store, _ := setup(t)

	// 20 个并发读同一个未缓存的 key，singleflight 应合并为 1 次回源
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := c.Get(ctx, "d1"); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("并发读出错: %v", err)
	}
	// 分布式锁 + singleflight 双重保护，回源次数应该很少（理想为 1）
	if got := atomic.LoadInt64(&store.reads); got > 2 {
		t.Fatalf("并发回源次数过多，击穿保护失效: %d", got)
	}
}
