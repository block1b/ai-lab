// Package lock 实现一个带 value 校验的 Redis 分布式锁。
//
// 解决的两个经典坑：
//   1. 加锁：必须用单条 `SET key token NX EX ttl` 原子完成。
//      不能用 `SETNX` + `EXPIRE` 两步——两步之间进程崩溃，锁永不过期（死锁）。
//      go-redis 的 SetNX(ctx, key, token, ttl) 发的就是单条 SET NX EX。
//   2. 解锁：必须校验 value 是自己的 token 再删，且"比对+删除"要在 Lua 里原子完成。
//      否则 A 的锁过期后 B 拿到新锁，A 业务结束直接 DEL 会删掉 B 的锁（见 README 时序图）。
//
// 为什么"GET 比对 + DEL"两步也不行：
//   两步之间锁可能刚好过期、B 拿到新锁，于是 DEL 删的是 B 的。
//   只有把 GET/比对/DEL 放进一段 Lua 脚本，靠 Redis 单线程执行来保证原子。
package lock

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// unlockLua 比对 token 一致才删除。
// KEYS[1]=锁 key，ARGV[1]=持有者的 token。返回 1=删成功，0=锁不属于自己（已过期或被他人持有）。
const unlockLua = `
if redis.call("get", KEYS[1]) == ARGV[1] then
    return redis.call("del", KEYS[1])
else
    return 0
end
`

// renewLua 比对 token 一致才续期。看门狗用，避免业务没跑完锁先过期。
// ARGV[2]=新 TTL（毫秒）。返回 1=续期成功，0=锁已不属于自己。
const renewLua = `
if redis.call("get", KEYS[1]) == ARGV[1] then
    return redis.call("pexpire", KEYS[1], ARGV[2])
else
    return 0
end
`

var (
	unlockScript = redis.NewScript(unlockLua)
	renewScript  = redis.NewScript(renewLua)
)

// Lock 表示一个已持有的锁句柄。Unlock 只会删自己的锁。
type Lock struct {
	rdb        *redis.Client
	key        string
	token      string
	expiration time.Duration
}

// Acquire 尝试加锁。
// 返回的 got=false 表示锁被别人持有（不是错误，调用方应退避重试）；err 非空表示 Redis 故障。
func Acquire(ctx context.Context, rdb *redis.Client, key string, ttl time.Duration) (*Lock, bool, error) {
	token, err := newToken()
	if err != nil {
		return nil, false, err
	}
	// 单条 SET NX EX，原子完成"占位 + 设过期"，无中间崩溃窗口。
	got, err := rdb.SetNX(ctx, key, token, ttl).Result()
	if err != nil {
		return nil, false, err
	}
	if !got {
		return nil, false, nil
	}
	return &Lock{rdb: rdb, key: key, token: token, expiration: ttl}, true, nil
}

// Unlock 释放锁：Lua 脚本内"比对 token + 删除"原子完成。
// 返回 released=false 表示锁已过期或已被他人持有，此时不动任何 key——这正是防误删的关键。
func (l *Lock) Unlock(ctx context.Context) (bool, error) {
	n, err := unlockScript.Run(ctx, l.rdb, []string{l.key}, l.token).Int()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// Renew 续期（看门狗用）：只有锁仍属于自己时才延长 TTL。
// 注意：业务执行时间可能超过初始 TTL，生产应起一个 ticker 定期调用本方法。
func (l *Lock) Renew(ctx context.Context, ttl time.Duration) (bool, error) {
	n, err := renewScript.Run(ctx, l.rdb, []string{l.key}, l.token, ttl.Milliseconds()).Int()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// Token 返回本锁的唯一标识，便于日志排查"是谁持锁"。
func (l *Lock) Token() string { return l.token }

// newToken 生成 128bit 随机 token。
// 不能用进程内自增 ID：多实例部署时不同进程的 ID 会重复，退化成裸 DEL。
func newToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("生成锁 token 失败: %w", err)
	}
	return hex.EncodeToString(b), nil
}
