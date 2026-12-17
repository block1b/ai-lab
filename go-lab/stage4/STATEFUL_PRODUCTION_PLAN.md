# StatefulAgent 生产级优化方案（仅方案，暂未实现）

> 状态：2026-12-15 记录，未改代码。当前 `stateful.go` 是可离线跑通的教学版：
> `SessionStore` 是内存 map、按"轮"裁剪、摘要器未接 LLM、长期记忆未串进链路。
> 以下三步按面试性价比排序，每步都给出改动点、验收标准与诚实边界。

---

## 第 1 步：token 预算裁剪（替代按轮裁剪）

**目标**：把 `StatefulAgent.windowTurns` 从"轮数"换成"token 预算"，让窗口控制真正对齐上下文成本。

**改动点**
- 新增 `TokenEstimator` 接口（如 `Estimate(text string) int`）。离线先用 `len([]rune)/4` 粗估，接线上模型时换 tiktoken 精确计数。
- `buildContext` 改为从新到旧累加消息 token，超过预算才淘汰最早的一轮并触发摘要；`windowTurns` 保留为硬上限兜底（防单轮超长撑爆）。
- `ShortTermMemory` 增加按 token 的裁剪方法，保留现有 `Trim()` 作为教学版对照。

**验收标准**
- 构造"1 条长消息 + 5 条短消息"用例，断言组装后的 prompt token 不超预算；
- 摘要失败降级为原文拼接的行为仍生效（回归现有 `TestSummaryFailureKeepsOriginals`）。

**面试价值**：从"按轮"到"按 token"是"能用"到"能用好"的分界线；按轮裁剪时 2 轮长回答可能比 6 轮短问答占更多 token。

---

## 第 2 步：长期记忆接入 StatefulAgent

**目标**：让跨会话事实真正复用，而不是只有 `LongTermMemory` 组件在自测里空转。

**改动点**
- `StatefulAgent` 增加 `memory *LongTermMemory` 与 `extract func(ctx, msgs) ([]string, error)` 两个可注入字段。
- **读钩子**：`buildContext` 开头按当前问题 `Recall(ctx, question, k)`，把事实拼成一段 system message，放在摘要之前。
- **写钩子**：`RunWithThread` 成功后异步抽取结论并 `Remember`——必须在独立 goroutine，不阻塞回答；抽取失败只记日志。
- 防污染：只在出现"结论信号"（用户偏好、显式确认、稳定数字）时写入，不能每轮都写。

**验收标准**
- 两个不同 thread 之间能召回同一条事实；
- 抽取函数返回 error 时不影响本轮问答与原文落库。

**面试价值**：能讲清"写入靠显式抽取、读取靠 Recall 注入"这个不对称结构——这是长期记忆和短期记忆的本质区别。

---

## 第 3 步：Redis SessionStore（带 TTL 滑动续期）

**目标**：补持久化与会话生命周期治理，解决内存 map 无上限、重启即丢的问题。

**改动点**
- 实现与现有 `SessionStore` 相同的 `History/Append/Clear/Len` 方法，底层换成 Redis（复用 `src/redis-lab` 的 go-redis 依赖）。
- key 设计：`agent:session:{threadID}`，value 为消息 JSON 数组；每次 `History`/`Append` 都 `EXPIRE` 刷新 TTL（滑动过期）。
- 冷热分层：超过 N 天未访问的会话归档到 DB/对象存储，Redis 侧删除；需要时按 threadID 加载回热存储。
- 并发：同 thread 的并发写要用 Redis `WATCH` 或 Lua 保证原子性——现在进程内 `sync.Mutex` 在多实例部署下失效。

**验收标准**
- 进程重启后历史仍在；TTL 到期后 key 自动消失；归档会话可恢复。

**面试价值**：把已复习的 Redis TTL / 滑动续期知识和 Agent 状态治理串成一条线，也顺带解释"为什么 Store 不裁剪原文"——冷数据归档而非改写，保证可逆。

---

## 明确未覆盖（诚实边界）

- 人工确认 / 敏感信息过滤（写长期记忆前的内容安全审查）
- 可观测性：token 消耗、摘要失败率、召回命中率监控
- 多租户隔离与配额（每用户会话数上限）
- 以上三步均未实现，面试时不得表述为"已落地"。
