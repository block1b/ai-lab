package lock

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func setup(t *testing.T) (*redis.Client, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	return redis.NewClient(&redis.Options{Addr: mr.Addr()}), mr
}

func TestAcquireUnlock(t *testing.T) {
	ctx := context.Background()
	rdb, _ := setup(t)

	l, got, err := Acquire(ctx, rdb, "lock:test", 3*time.Second)
	if err != nil || !got {
		t.Fatalf("加锁失败: got=%v err=%v", got, err)
	}
	if l.Token() == "" {
		t.Fatal("token 不应为空")
	}

	released, err := l.Unlock(ctx)
	if err != nil || !released {
		t.Fatalf("解锁应成功: released=%v err=%v", released, err)
	}
	// 二次解锁应失败（锁已不在），且不能误伤同 key 的新锁
	released, err = l.Unlock(ctx)
	if err != nil || released {
		t.Fatalf("重复解锁应返回 false: released=%v err=%v", released, err)
	}
}

func TestMutex(t *testing.T) {
	ctx := context.Background()
	rdb, _ := setup(t)

	l1, got, err := Acquire(ctx, rdb, "lock:test", 3*time.Second)
	if err != nil || !got {
		t.Fatalf("首次加锁失败: got=%v err=%v", got, err)
	}
	// 同一 key 第二把锁应拿不到
	_, got, err = Acquire(ctx, rdb, "lock:test", 3*time.Second)
	if err != nil || got {
		t.Fatalf("互斥失效：第二把锁不应拿到, got=%v err=%v", got, err)
	}
	_ = l1
}

// 核心用例：A 的锁过期后 B 拿到新锁，A 的 Unlock 绝不能删掉 B 的锁。
func TestExpiredOwnerCannotDeleteOthersLock(t *testing.T) {
	ctx := context.Background()
	rdb, mr := setup(t)

	// A 加锁，TTL=1s
	a, got, err := Acquire(ctx, rdb, "lock:test", time.Second)
	if err != nil || !got {
		t.Fatalf("A 加锁失败: got=%v err=%v", got, err)
	}

	// 模拟 A 业务执行超时：快进到锁过期
	mr.FastForward(2 * time.Second)

	// B 拿到新锁
	b, got, err := Acquire(ctx, rdb, "lock:test", 5*time.Second)
	if err != nil || !got {
		t.Fatalf("B 应能在 A 过期后加锁: got=%v err=%v", got, err)
	}
	bTokenBefore, _ := rdb.Get(ctx, "lock:test").Result()

	// A 的裸 DEL 会在这里删掉 B 的锁；带校验的 Unlock 必须返回 false 且不动 key
	released, err := a.Unlock(ctx)
	if err != nil || released {
		t.Fatalf("过期持有者解锁应失败: released=%v err=%v", released, err)
	}
	bTokenAfter, _ := rdb.Get(ctx, "lock:test").Result()
	if bTokenAfter != bTokenBefore {
		t.Fatalf("A 误删了 B 的锁！before=%q after=%q", bTokenBefore, bTokenAfter)
	}
	if bTokenAfter != b.Token() {
		t.Fatalf("B 的 token 被改动: got=%q want=%q", bTokenAfter, b.Token())
	}

	// B 仍能正常解锁
	released, err = b.Unlock(ctx)
	if err != nil || !released {
		t.Fatalf("B 解锁应成功: released=%v err=%v", released, err)
	}
}

// 看门狗续期：只有仍持有锁时才能延长 TTL，过期后不能给别人的锁续期。
func TestRenewOnlyByOwner(t *testing.T) {
	ctx := context.Background()
	rdb, mr := setup(t)

	a, got, err := Acquire(ctx, rdb, "lock:test", time.Second)
	if err != nil || !got {
		t.Fatalf("加锁失败: got=%v err=%v", got, err)
	}

	ok, err := a.Renew(ctx, 10*time.Second)
	if err != nil || !ok {
		t.Fatalf("持有者续期应成功: ok=%v err=%v", ok, err)
	}
	if ttl := mr.TTL("lock:test"); ttl < 9*time.Second {
		t.Fatalf("续期后 TTL 应约为 10s, got=%v", ttl)
	}

	// A 的锁过期，B 拿锁
	mr.FastForward(11 * time.Second)
	_, got, err = Acquire(ctx, rdb, "lock:test", 5*time.Second)
	if err != nil || !got {
		t.Fatalf("B 加锁失败: got=%v err=%v", got, err)
	}
	// A 续期不能影响 B 的锁
	ok, err = a.Renew(ctx, 30*time.Second)
	if err != nil || ok {
		t.Fatalf("非持有者续期应失败: ok=%v err=%v", ok, err)
	}
	if ttl := mr.TTL("lock:test"); ttl > 6*time.Second {
		t.Fatalf("A 不应延长 B 锁的 TTL, got=%v", ttl)
	}
}
