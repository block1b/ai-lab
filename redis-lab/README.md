# Redis 实战样例（Go + go-redis v9）

两个场景，直连 Mac mini 上的真实 Redis + MySQL，用于复习与面试讲解。

## 环境准备

```bash
# 在 Mac mini（192.168.1.4）上执行，Redis 7 + MySQL 8
docker compose up -d
docker ps   # 确认 lab-redis / lab-mysql 起来

# Windows 侧运行样例（默认连 192.168.1.4，可用环境变量覆盖）
cd src/redis-lab
go run ./cmd/demo cache    # 场景1
go run ./cmd/demo status   # 场景2
go test ./...              # 离线单测（miniredis，不依赖真实服务）
```

连接地址：`REDIS_ADDR=127.0.0.1:6379`、`MYSQL_DSN='lab:...@tcp(...)/devicelab?...'` 可覆盖默认值。

## 项目结构

```
internal/
  model/   设备与状态的领域对象（GORM + JSON tag）
  db/      GORM/MySQL：GetDevice / UpdateDevice(乐观锁) / UpsertStates(批量)
  cache/   场景1：Cache-Aside（internal/cache/device_cache.go）
  lock/    带 token 校验的分布式锁：SET NX EX + Lua 校验删锁/续期（internal/lock/lock.go）
  status/  场景2：Stream + 消费组 + 批量合并（internal/status/writer.go）
cmd/demo/ 两个场景的可运行入口
```

---

## 场景1：设备基本信息缓存（Cache-Aside）

### 模式

```
读：Redis GET → 命中返回
               → 未命中：查 MySQL → SET 回填（TTL + 随机抖动）→ 返回
写：MySQL UPDATE（带 version 乐观锁）→ 成功后 DEL 缓存
```

### 三个必讲的防护

| 问题 | 现象 | 本样例的做法 |
|---|---|---|
| **缓存穿透** | 查不存在的 id，每次都穿透到 DB | 写空值哨兵 `-` + 60s 短 TTL（`nullValue`/`nullTTL`） |
| **缓存击穿** | 热点 key 过期瞬间，大量请求打穿 DB | 进程内 singleflight + Redis `SET NX` 分布式锁双保险 |
| **缓存雪崩** | 大量 key 同时过期 | TTL = 5min + 0~60s 随机抖动（`ttlJitter`） |

### 面试高频问答

**Q：为什么是"删缓存"而不是"更新缓存"？**
1. 懒计算：写多读少时，更新缓存可能白做（写了没人读）；删除则下次读时按需加载。
2. 避免并发写乱序：线程 A、B 先后更新 DB，若各自写缓存，顺序可能颠倒导致缓存是旧值；删除则下次读必回源取最新。

**Q：为什么"先更新 DB 再删缓存"，不能反过来？**
先删缓存再更新 DB，有个危险窗口：删完缓存后，并发读线程从 DB 读到**旧值**并回填缓存，随后 DB 才更新完——缓存里就一直是旧值，直到 TTL 过期。先更新 DB 再删缓存，最坏情况是"删缓存前有人读到旧值"，但那次读发生在 DB 更新前，本来就是旧值，且随后缓存被删，下次读会拿到新的。

**Q：先更新 DB 再删缓存就一定一致吗？**
不是，仍有极小窗口：读线程回源拿到旧值、写线程更新 DB 并删缓存、读线程这时才把旧值 SET 进去。概率极低（要求读线程回填慢于写线程删缓存）。生产解法：**延迟双删**（删一次→sleep 几百 ms→再删一次），或订阅 MySQL binlog（Canal）异步删缓存，或引入 MQ 保证删除重试。本样例是教学版，删失败时返回错误要求上层重试（`Update` 里 `删除缓存失败，需要重试` 的注释）。

**Q：空值哨兵和布隆过滤器怎么选？**
空值哨兵简单但不严谨：如果后来真的新增了这个 id，缓存里还是空值，要等 TTL 或主动删。布隆过滤器能挡住"确定不存在"的查询且无此问题，但实现复杂、有误判率。本样例选空值哨兵，够用且好讲。

**Q：分布式锁为什么用 `SET NX` 而不是 `SETNX` + `EXPIRE` 两步？**
两步非原子：SETNX 成功但进程崩溃在 EXPIRE 前，锁永不过期。`SET key val NX EX seconds` 是原子操作。go-redis 的 `SetNX(ctx, key, val, ttl)` 就是这条命令（源码 `string_commands.go` 里发的是 `set key val ex N nx`，不是两条命令）。

**Q：`SETNX` + `EXPIRE` 两步到底什么时候能用？**
几乎没有正当场景，只有三类可以接受或必须这么做：
1. **Redis < 2.6.12**：`SET` 还不支持 `NX/EX` 选项，只能用两步（现在基本遇不到）。
2. **确定不需要过期时间的永久标记**：只发 `SETNX` 不发 `EXPIRE`，比如一次性的幂等初始化标记（"这个任务是否已执行过"）。此时没有第二步，也就不存在崩溃窗口；靠业务定期清理或手动删。
3. **能容忍死锁后果的极短临界区**：比如本地测试、单实例且加锁逻辑极简，崩了人工介入即可。
除此之外（尤其是"业务执行时间不确定"的分布式锁）都应改用单条 `SET NX EX`。两步法即使补上 `defer EXPIRE` 也不够——defer 只在函数正常返回时执行，进程被 kill/断电照样留死锁。

**Q：删锁为什么要校验 value？怎么校验？**
不校验的致命时序：A 加锁(TTL=3s) → A 业务阻塞超过 3s，锁自动过期 → B 拿到新锁 → A 业务结束执行裸 `DEL lock` → **删掉的是 B 的锁** → C 又能加锁，并发失控。

正确做法两步：
1. 加锁时 value 存**唯一随机 token**（`internal/lock` 用 `crypto/rand` 生成 128bit，不能用进程内自增 id——多实例会重复）。
2. 解锁用 **Lua 脚本**把"比对 token + 删除"合成一个原子操作：
   ```lua
   if redis.call("get", KEYS[1]) == ARGV[1] then
       return redis.call("del", KEYS[1])
   else
       return 0
   end
   ```
   为什么不用"GET 比对 + DEL"两步？两步之间锁可能刚好过期被 B 拿走，DEL 又删错人。只有 Lua 靠 Redis 单线程执行保证原子。

同理，看门狗续期也要用 Lua 校验 token 后再 `PEXPIRE`，否则会给别人的锁续命。本项目的 `internal/lock/` 已完整实现 `Acquire`（单条 SET NX EX）、`Unlock`、`Renew`，并有专项测试 `TestExpiredOwnerCannotDeleteOthersLock` 覆盖误删场景。

**Q：锁的 TTL 设多长？**
两难：太短锁先过期→并发；太长持锁者崩溃后长期阻塞。生产用**看门狗续期**（`Renew` 方法），按业务最大执行时间设初始 TTL，后台 ticker 定期续期，业务结束停止续期并解锁。本样例缓存击穿场景用固定 3s 是简化版。

---

## 场景2：设备状态批量同步（Write-Behind 变体）

### 模式

```
设备上报（高频）→ XADD stream:device:state（O(1)，只写内存）
                → HSET dev:state:latest（实时看板查最新值，O(1)）
后台 worker：
  XREADGROUP 批量读 → 按 device_id 合并（同设备只留 timestamp 最大）
  → 一次 INSERT ... ON DUPLICATE KEY UPDATE 写 MySQL → XACK 确认
```

### 为什么这样设计

- **削峰**：2 万台设备高频上报，直写 DB 会打爆连接池；Redis 先扛住。
- **合并**：同一设备 1 秒上报 10 次，只写库 1 次（最后一次状态）。demo 里 100 次上报合并成 3 条 DB 写入。
- **可靠**：Stream 持久化 + AOF；未 XACK 的消息在 PEL（Pending Entries List）里，可重试。

### 面试高频问答

**Q：三种写策略的区别？**
- **Write-Through（写穿）**：写时同时写缓存和 DB，强一致但写延迟高。
- **Write-Behind（写回）**：只写缓存，异步批量刷 DB，写最快但有丢数据风险（缓存宕机且未持久化）。本样例是它的 Stream 变体——用 Stream 的持久化补上了可靠性。
- **旁路缓存（Cache-Aside）**：场景1用的，读时加载、写时删缓存。

**Q：DB 写失败了怎么办？会丢数据吗？**
本样例：写失败就不 XACK，消息留在 PEL 里，下一轮重试（worker 的 `drainOnce` 先读 PEL 的 `"0"` 再读新消息）。配合 AOF，进程崩溃后重启仍能从 Stream 恢复。**这里有个真实踩过的坑**：如果 worker 只读 `">"`（新消息），失败消息会永远躺在 PEL 里不被重试——本样例测试 `TestWorker_FailureKeepsMessageInPEL` 专门覆盖了这点。

**Q：多个 worker 会重复消费吗？**
不会重复处理同一条：同一消费组内，一条消息只会投递给一个消费者。要广播给多个业务方需要建多个消费组。消费者崩溃后，它未确认的消息可以被 `XAUTOCLAIM` 认领给其他消费者。

**Q：批量合并的幂等怎么保证？**
两层：① worker 合并时按 `timestamp` 取最大，乱序到达也不怕（`mergeLatest`）；② DB 层 `device_id` 是主键，用 `ON DUPLICATE KEY UPDATE` 覆盖写，重复消费也只是覆盖成相同值，不会重复插入。

**Q：Stream 消息会无限增长吗？**
会，需要裁剪：`XADD ... MAXLEN ~ 10000` 近似裁剪，或定期 `XTRIM`。本样例没加（数据量小），面试时要主动提这一点。

**Q：这个方案和 Kafka 有什么区别？什么时候换 Kafka？**
Redis Stream 轻量、延迟低、运维简单，适合单机房内部削峰；Kafka 有分区并行、多消费者组、长期留存、回溯消费，适合跨系统事件流、需要高吞吐和审计的场景。量级上：十万级/天用 Stream 够，百万/千万级或要对接大数据生态就上 Kafka。

---

## 诚实的边界（面试别吹）

- 这是**学习样例**：真实项目用连接池调优、完整的监控告警、binlog 订阅删缓存、分布式的延迟双删、`XAUTOCLAIM` 认领死消费者、Stream 裁剪策略。
- 单测用 `miniredis`（协议兼容的内存 Redis），不需要真实服务即可跑；demo 才连真实 Redis + MySQL。
- `go test ./...` 全绿，`go build ./...` 通过。
