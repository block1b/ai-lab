# 阶段 5｜工程化：四种 Agent 模式的生产完善方案

> 定位：本阶段是 go-lab stage4 四个教学样例的**生产化改造计划**，对应打卡表第 13-14 周（约 40h）。  
> 状态：方案一（ReAct，`stage5/`）、方案二（Plan，`stage5/plan/`）、方案三（Supervisor，`stage5/supervisor/`）已实现；方案四仍是计划。所有方案基于 Go + Eino v0.9.23，不套用 Python LangChain 的组件名。  
> 相关：`stage4/STATEFUL_PRODUCTION_PLAN.md` 是本文件"方案四"的早期独立版本，以本文件为准。

**输入**：stage4 的四个可离线跑通样例（`agent.go` / `planning.go` / `supervisor.go` / `stateful.go`）  
**输出**：四种模式各自的生产级完善方案（本文为计划，代码待实现）  
**验收**：成本可量化 / 延迟达标 / 有兜底 / 可观测 / 并发隔离

---

## 一、四种模式对照

| 模式         | 教学样例            | 核心拓扑                           | 生产化首要矛盾                      |
| ---------- | --------------- | ------------------------------ | ---------------------------- |
| ReAct      | `agent.go`      | 模型决策 ↔ 工具执行 循环                 | 无状态、工具全量注入、`MaxStep` 只管步数不管钱 |
| Plan       | `planning.go`   | `plan → execute → summarize` 图 | 解析脆弱、串行无并发、`trace` 单例并发串数据   |
| Supervisor | `supervisor.go` | Host 分派 → Specialist 并行 → 汇总   | 路由靠自然语言、无失败降级、工具集静态          |
| Stateful   | `stateful.go`   | Store 存原文 + 读路径窗口/摘要           | 按轮裁剪、长期记忆未串入、内存 Store 重启即丢   |

**分层关系**：三者不是互斥开关，而是分层组合——Supervisor 在最外层分派，Specialist 内部可以是 Plan 图或 ReAct，Stateful 作为横切包装提供会话状态。生产常见链路为 `Supervisor 路由 → Plan 拆解 → ReAct 执行 → Stateful 管上下文`；但每多一层就多一次 LLM 调用和失败面，简单任务优先单 ReAct。

### 模式全景：这四种不是全部

以下按四个维度归类常见 Agent 模式，**√** 表示已在 stage4 落地，其余为本工程未覆盖的扩展模式：

| 维度         | 已落地（√）                     | 其他常见模式（未覆盖）                          |
| ---------- | -------------------------- | ------------------------------------ |
| 单体推理       | √ ReAct、√ Plan & Execute   | 反思修正（Reflexion）、ToT / CoT            |
| 多 Agent 拓扑 | √ Supervisor               | 路由分发（Router）、编排器-工人、辩论 / 投票          |
| 工作流        | —                          | 提示链（Prompt chaining）、评估-优化、并行执行、人在回路 |
| 横切能力       | √ Stateful / Memory、√ 工具调用 | 护栏过滤、可观测                             |

**为什么并列成"四种"**：它们分属不同维度，不是同一套分类——ReAct / Plan 是单体推理范式，Supervisor 是多 Agent 拓扑，Stateful 严格说是会话状态横切层。学习路径为了逐一实现核心机制而归并，不是穷举。

**为什么只挑这四种**：覆盖了从单体到多体的核心原语，组合起来能搭出大部分应用；其余模式多是变体或组合——Evaluator-Optimizer = 两 Agent + 一次 Reflect，Router 是 Supervisor 的简化版。Eino 另有 `chain` / `parallel` / `graph` 等编排原语，但 stage4 掌握这四种已足够支撑 stage5 工程化，不必为凑齐模式而扩样例。

---

## 二、方案一：ReAct（`agent.go`）生产完善

> **实现位置**：本目录即 stage5 的主实现，`package main`，与所有其他 stage 零引用、完全自包含。  
> `copilot/` 是早期参考副本，不再更新；`COMPARISON.md` 是当时的历史对比快照，不再新增内容。
>
> **文件结构**（按职责拆分，一文件一关注点）：

|   |   |   |
| - | - | - |

> | 文件                         | 职责                                                                                                              |
> | -------------------------- | --------------------------------------------------------------------------------------------------------------- |
> | `main.go`                  | CLI 入口、flag、trace 打印                                                                                            |
> | `selftest.go`              | 离线自测（零成本）                                                                                                       |
> | `runtime.go`               | Agent 组装与单轮 `run` 编排                                                                                            |
> | `session.go`               | 会话状态：threadID 隔离、只追加原文                                                                                          |
> | `memory.go`                | 读路径预算感知裁剪 + 事实抽取压缩（`factExtractor`）                                                                             |
> | `budget.go`                | 最后防线裁剪（跳过超长条）+ 真实 token 记账                                                                                      |
> | `middleware.go`            | 工具治理：调用去重缓存、错误分级、超时、trace                                                                                       |
> | `trace.go`                 | 每次 Run 独立的可观测记录                                                                                                 |
> | `answer.go`                | `submit_answer` 结构化收口、严格 JSON Schema（required/enum/minLength/additionalProperties=false）与校验；`status` 双状态含合法拒答出口 |
> | `selector.go`              | 工具白名单：`bm25Selector`（主）/ `bigramSelector`（对照）/ `hybridSelector`（RRF 融合）                                         |
> | `bm25.go`                  | BM25 打分核心，算法对齐 stage3（k1=1.5, b=0.75，中文单字+相邻两字）                                                                 |
> | `rrf.go`                   | RRF 倒数排序融合示例：标准等权 + 加权两种写法（K=60，对齐 stage3）                                                                      |
> | `tools.go` / `validate.go` | 财报工具集（内联，不引用 stage4/tools）与入参校验                                                                                 |
> | `config.go`                | 模型配置（内联，不引用 pkg/config）                                                                                         |
> | `*_test.go`                | 按模块拆分的单元测试，共 25 项                                                                                               |
>
> 验证：`go build ./stage5`、`go test ./stage5 -v`（25 项 PASS）、`go run ./stage5 --selftest`（13 项 PASS）。  
> 历次改动 diff：`CHANGES.diff`（三处 review 修正）、`CHANGES_BC.diff`（预算裁剪 B+C 重构）、`CHANGES_SCHEMA.diff`（严格 schema）、`CHANGES_REFUSAL.diff`（拒答出口）。

**样例现状**：`NewAgent` 用 `react.NewAgent` + `react.AgentConfig{ToolCallingModel, ToolsConfig, MessageModifier, MaxStep}`；`Run` 每次只传当前 question，不带历史。

### 任务清单 · 状态

- [x] 用 `StatefulAgent`（`stateful.go`）包装 ReAct，`GenerateFunc` 用闭包 `func(ctx, msgs){ return ag.Generate(ctx, msgs) }` 适配
- [x] `buildContext` 读路径复用 `ShortTermMemory.Trim()/Get()`，摘要前置为 SystemMessage
- [x] 确认 Store 只追加原文，摘要不写入 Store（保持可逆/可回放）

### 任务清单 · 工具治理

- [x] 按场景做工具白名单/检索，只绑定相关子集，避免全量 `WithTools` 撑大 token 并干扰选择
- [x] 给每个 `InvokableTool` 包一层执行器：`context.WithTimeout` + 幂等键 + 错误分级
- [x] 可重试错误（网络/限流）才重试；业务错误回填让模型改策略，不做机械重试
- [x] 最终答案用结构化收口（提交工具 / Structured Output），强制带数字与来源字段

### 任务清单 · 预算与观测

- [x] `MaxStep` 之外增加 token 总预算与全局 `context` deadline（步数护栏 ≠ 成本护栏）
- [x] 记录每一步的工具名 / 参数 / 耗时 / token，输出可查询的 trace

### 验收标准

- 长对话下组装后的上下文 token 不超预算；工具失败不中断循环且带错误标记；最终答案通过 schema 校验。

---

## 三、方案二：Plan（`planning.go`）生产完善

> **实现位置**：`stage5/plan/`，独立 `package main`，与 stage5 根目录及其他 stage 零引用、完全自包含。  
> 与方案一同构但目录隔离：两个 `package main` 各有自己的 `buildTools` / `newChatModel` / `usageAccum` 等符号，互不干扰。

> **文件结构**（按职责拆分）：

> | 文件 | 职责 |
> | --- | --- |
> | `step.go` | `Step{ID,Tool,Args,DependsOn}` + `planInput` 严格 schema；DAG 校验（重复/悬空/环/工具白名单）+ Kahn 拓扑分层 |
> | `plan.go` | 规划节点：`submit_plan` 严格工具调用替代正则；把注册工具集的 `Info()` 序列化进 prompt 作为工具目录（不注册到 `WithTools`，仅文本上下文）；解析/校验失败回灌重试，失败次数进 trace |
> | `executor.go` | 拓扑分层并发（`sync.WaitGroup`，等价 errgroup）、工具 timeout + transient 重试、失败隔离、每步写 checkpoint；同层启动前解析参数引用，失败不调工具；执行前查工具缓存 |
> | `resolve.go` | 参数引用解析：`{{步骤id.字段}}` 执行时注入上游输出（数字保持类型、文本可内嵌拼接）；未完成的引用按业务错误隔离 |
> | `checkpoint.go` | `StepSnapshot`（含 `Version` 乐观锁版本）/ `StepResult`（含 `Cached`）+ `CheckpointStore` 接口 + mem/file 实现（各实现 Save 均自增 version） |
> | `checkpoint_sql.go` | SQL 断点：读-合并-条件写的 CAS（MySQL/SQLite 共用的 `UPDATE ... WHERE version=?`，冲突重试）；Steps/Question 以首次固化为准，Done 逐项合并；Purge 清理 |
> | `cache.go` | `ToolCache` 接口 + mem LRU(TTL) / Redis(go-redis v9) 实现；key 规范化哈希、缓存故障降级为 miss |
> | `verify.go` | 事实核验（答案数字必须在执行结果里）+ 失败步骤显式标注进汇总上下文 |
> | `graph.go` | `compose.NewGraph` 串 plan→execute→summarize；上下文经 ctx 传；planNode 命中快照复用固化 DAG（校验 Question 一致、跳过 LLM），首次规划后立刻 Save 固化，execNode 以快照 Steps 为准 |
> | `runtime.go` | `runConfig`、默认 plan/sumFn、`run()` 每次新建 trace + runID；前置 Load 断点注入 `planRequest.Resume`；注入 Cache/CacheTTL/白名单 |
> | `infra.go` | 内联模型配置、token 记账、工具集（get_metric 输出结构化 JSON 供引用）、入参校验（不引用 stage4/pkg） |
> | `trace.go` | 每次 Run 独立 `PlanTrace`，`withTrace` 经 ctx 下发，天然并发隔离 |
> | `main.go` / `selftest.go` | CLI（`--cp-driver` / `--cache` 切换后端）/ 离线自测 19 项（含中断→续跑闭环、断点 CAS 并发合并） |
> | `*_test.go` | 按模块拆分的单元测试，44 个测试函数 / 67 项断言（含子测试）；`resume_test.go` 覆盖 runID 复用冲突，`checkpoint_cas_test.go` 覆盖并发合并/冲突重试/DAG 固化/问题冲突 |

**样例现状**（已改造）：原 `parseSteps` 正则抓取 → `submit_plan` 严格工具调用；单例 `PlanResult` → 每次 Run 独立的 `PlanTrace`；线性 `[]string` → DAG。

### 任务清单 · 规划可靠性

- [x] 规划输出改用 Structured Output / 强制 JSON schema，去掉正则抓取，解析失败率纳入监控
- [x] 步骤从 `[]string` 升级为 `[]Step{ID, Tool, Args, DependsOn}`，表达依赖而非线性序列

### 任务清单 · 执行与并发

- [x] 无依赖步骤并发执行（`sync.WaitGroup`，与 errgroup 等价，避免新增依赖），有依赖按拓扑序调度
- [x] 数据依赖：`DependsOn` 只管顺序/成败传播，参数里的 `{{步骤id.字段}}` 在执行时注入上游结构化输出（数字保持类型），未完成的引用按业务错误隔离——补上 Plan 模式缺失的数据流
- [x] 每步加工具 timeout + 可重试错误重试，失败步骤隔离，不让整批失败

### 任务清单 · 缓存、断点与一致性

- [x] 工具结果缓存：Redis（go-redis v9）为主、mem LRU 为本地/测试；key = 工具名 + 参数规范化哈希，只缓存确定性只读工具，错误不缓存，缓存故障降级为 miss
- [x] 节点间加 checkpoint：MySQL（生产）/ SQLite（单机）/ file（本地）/ mem（单测）四种实现共用 `CheckpointStore` 接口，key=runID，失败从断点续跑
- [x] 断点乐观锁（CAS）：`Save` 改为读最新 → 校验问题一致 → 合并 Done → `UPDATE ... WHERE version=?` → 冲突重读重试；多进程抢同一 runID 时各自完成的步骤不互相覆盖，Steps/Question 以首次固化为准
- [x] 断点固定 DAG（方案 A）：首次规划后立刻把 Steps 固化进快照；`run()` 前置 Load，重跑时复用旧 DAG 并跳过规划 LLM（校验 Question 一致、不一致直接拒绝换 runID），杜绝两次规划漂移导致 stepID/args 与旧 `Done` 失配或错误复用旧 Output
- [x] `trace` 改为每次运行独立实例（经 context 传递），消除并发串数据；缓存命中与断点命中分别标记 `Cached`
- [x] 汇总前做事实核验：答案中的数字必须能在执行结果里找到，缺数据拒答出口
- [x] 失败步骤显式标注进汇总上下文

### 后端选型建议

| 场景 | 断点存储 | 工具缓存 | 理由 |
| --- | --- | --- | --- |
| 离线自测 / 单测 | mem | mem | 零外部依赖，进程内隔离 |
| 本地开发、单机长期运行 | sqlite | mem | 纯 Go 驱动无 cgo；SQLite 单连接串行写，避免锁竞争 |
| 生产多实例部署 | mysql | redis | 断点需持久化与跨实例续跑；缓存跨实例共享且可设 TTL 自动失效 |
| 本地多进程联调 | file | mem/off | file 原子替换够用，缓存不必跨进程 |

**缓存与断点的边界**：缓存丢了只是多算一次，不破坏正确性（工具须确定性只读）；断点决定续跑正确性，优先保证持久化。故 Redis 连接失败在启动时直接报错，不静默降级到 mem。

**CLI 示例**：

```bash
go run ./stage5/plan --selftest                                    # 离线自测
go run ./stage5/plan --cp-driver mem --cache mem "2024年营收"        # 默认
go run ./stage5/plan --cp-driver sqlite --cp 'file:./plan.db' "问题" # 单机持久化
go run ./stage5/plan --cp-driver mysql --cp 'user:pass@tcp(127.0.0.1:3306)/ai_lab?parseTime=true' \
  --cache redis --redis-addr 127.0.0.1:6379 --cache-ttl 10m --run r1 "问题"
```

### 验收标准

- `go test ./stage5/plan`（67 项 PASS，含 miniredis 验证 Redis 读写/TTL、SQLite 内存库验证 CAS 合并/冲突重试/DAG 固化/Purge、工具目录注入 prompt、参数引用类型注入与错误边界、runID 复用冲突拒绝）、`go run ./stage5/plan --selftest`（19 项 PASS）。
- 自测覆盖：并发 20 run trace 不串、4 步同层并发耗时 ~100ms（串行需 400ms）、file 断点续跑命中、工具结果缓存跨 run 命中、SQLite 断点续跑命中、编造数字触发拒答、**中断→续跑闭环**（第一次跑到中途 kill，第二次同 runID 且 planFn 故意漂移，验证 planFn 调用 0 次、复用 m 补跑 g、无漂移步骤）、**断点 CAS 并发合并**（两执行者基于同一 version 各写一步，Done 合并为 2 项、version 到 3）。
- 未用真实 LLM 验证（Key 401），全部为离线验证；MySQL/Redis 真机连接未实测，仅通过驱动编译与 miniredis 协议兼容验证。

---

## 四、方案三：Supervisor（`supervisor.go`）生产完善

> **实现位置**：`stage5/supervisor/`，独立 `package main`，与 stage5 根目录、`plan/`、`react/` 及所有 stage 零引用、完全自包含。  
> **关键取舍**：不用 Eino `host.NewMultiAgent`（它把路由/专家分支编成黑盒图，无法插入评测、兜底、循环检测），改为自建 `compose.NewGraph` 三节点（route → dispatch → summarize），保留 Host-Specialist 语义但全链路可控可注入。

> **文件结构**（按职责拆分）：

> | 文件 | 职责 |
> | --- | --- |
> | `contract.go` | 可判定 `RouteContract{Inputs,Outputs,Excludes,DependsOn,Use}` + `Match` + `Evidence`（覆盖率/特异性/证据强度）；替换含糊 `IntendedUse`；词表由评测集反向校准 |
> | `route.go` | Host 路由：严格 schema `submit_route`（specialists/reason/confidence）+ `ToolChoiceForced` 强制工具调用 + 解析重试 + 低置信度兜底；`routeViaModel` + `modelRouteFn` 把真实 Host 模型路由包装成可注入 `runConfig.Route` 的函数 |
> | `route_eval.go` | 路由评测集（9 条）+ 误派率量化 + `ruleRoute` 确定性契约基线（置信度由证据强度算出，无固定档位）；可注入真实模型路由 |
> | `background.go` | 运行背景：按 runID 隔离的 artifact KV，上游专家按契约 `Outputs` 写产出、下层专家按 `DependsOn` 裁剪读取并注入 SystemMessage，排序去重、返回复用 key/字节数；接口留 Redis 替换点 |
> | `breaker.go` | 每专家跨 run 共享的熔断状态机（closed→open→half-open→closed，`probeInFlight` 限制半开单探针）+ `expertResult` + 降级产物（带不可用说明） |
> | `tools.go` | 工具集内联副本 + 动态构造：`buildSpecialistTools` 按专家白名单 ∩ 请求租户/scope 双重过滤，替换静态 `filterTools` |
> | `batch.go` | 分批派发计划：按契约 `DependsOn` 把选中专家做拓扑分层，附着到 `routeDecision.Batches`；规则路由与模型路由共用 |
> | `executor.go` | 按批次派发（批内 `sync.WaitGroup` 并发、批间串行使背景稳定可见）+ 单专家 `context.WithTimeout` + 熔断 + 失败隔离降级 + 按契约读写背景并在 span 记 BackgroundKeys/BackgroundBytes + Batch 标识 |
> | `answer.go` | 专家结构化输出解析 + Host 只基于 evidence 汇总 + 事实核验（答案数字必须在 evidence 中）+ 拒答出口 |
> | `loopguard.go` | 循环检测：单专家派发次数上限 + 总步数 + 单次 run token 上限，触发即熔断该专家 |
> | `graph.go` | `compose.NewGraph` 三节点（route → dispatch → summarize），运行态经 ctx 传，不用闭包单例 |
> | `runtime.go` | `runConfig`（全依赖可注入）、`run()` 浅拷贝请求级字段 + 每次新建 trace / 子账本 + defer 清理背景、Guard/权限/usage ctx 注入；Breaker 由组装期初始化，`run()` 只读校验不写共享字段 |
> | `infra.go` / `trace.go` | 内联模型配置与 token 父子账本（ctx 优先记账）/ 每次 Run 独立 `SupTrace`，span 带 parent + specialist + BackgroundKeys/BackgroundBytes 标识，run 结束冻结单次 usage 增量快照 |
> | `main.go` / `selftest.go` | CLI（`--eval` 路由评测 / `--selftest` 离线自测 9 项 / `--route=model` 切真实 Host 模型路由）/ 离线自测 |
> | `*_test.go` | 按模块拆分的单元测试，55 个测试函数 / 55 项 PASS（含端到端 run、故障注入、并发 trace 隔离、规则路由置信度、模型路由注入、分批派发与契约背景交接、跨 run 熔断与半开单探针、单次 run usage 增量快照） |

**样例现状**（已改造）：黑盒 `host.NewMultiAgent` → 自建可控三节点图；含糊 `IntendedUse` → 可判定契约 + 评测集；静态工具集 → 按租户/权限动态构造。

### 任务清单 · 路由

- [x] 建路由评测集（9 条，覆盖单意图/复合意图/跨类边界），量化误派率；规则基线误派率 0%
- [x] `IntendedUse` 改成可判定 `RouteContract`（Inputs/Outputs/Excludes/Use），评测发现的 3 条误派反向校准了词表
- [x] 低置信度兜底：`decide()` 只保留一个专家并标 `fallback`，不硬派多专家放大错误；`ruleRoute` 置信度由契约证据强度（覆盖率 + 特异性 + 竞争罚 + 边缘擦词罚）算出，阈值真正可达

### 任务清单 · 专家协同

- [x] 专家输出结构化 `{answer, evidence, source, confidence}`，解析失败降级 partial；Host 只基于 evidence 汇总，不读专家自由正文
- [x] 运行背景（按 runID 隔离的 KV）：有依赖关系的上游专家产出按契约 `Outputs` 写 key，下层专家按 `DependsOn` 裁剪后作为 SystemMessage 注入（无依赖不广播）；排序去重、span 记 BackgroundKeys/BackgroundBytes 复用记录，`run()` 结束清理；接口留 Redis 替换点
- [x] 分批派发：`routeDecision.Batches` 按契约 `DependsOn` 拓扑分层，批内并发、批间串行，使前一批 evidence 对后一批稳定可见（无依赖时仍单批并发）
- [x] 专家调用加并发超时（单专家 15s）+ 跨 run 共享熔断状态机（半开 `probeInFlight` 单探针、panic 转降级以释放探测位）；单专家失败降级为带说明的部分答案，不拖垮整体
- [x] 按请求上下文（租户 + scope）动态构造 Specialist 工具集，白名单 ∩ 权限双重过滤，替换静态 `filterTools`

### 任务清单 · 防失控

- [x] 循环检测：单专家派发次数上限 + 总步数 + 单次 run token 上限，触发即熔断该专家
- [x] 每个 span 带 ParentID（host 根 span）+ specialist 标识，可定位是哪一环慢或错
- [x] 单次 run token 统计：`usageAccum` 父子账本（ctx 下发子账本、同步汇总父账本），run 结束 `attachTraceUsage` 冻结增量快照到 `SupTrace`；失败路径同样冻结

### 验收标准

- `go test ./stage5/supervisor`（55 项 PASS）、`go run ./stage5/supervisor --selftest`（9 项 PASS）、`go run ./stage5/supervisor --eval`（9 条评测 0 误派）。
- 自测覆盖：路由评测 0 误派、契约排除边界、低置信度兜底可达（边缘擦词 0.42 → fallback / 实质命中 0.68 → 直派）、熔断状态机全链路、背景 runID 隔离、单专家失败降级为部分答案、span 带 specialist 标识、20 并发 run trace 不串、分批派发与背景稳定交接。
- 单测额外覆盖：端到端 run（复合问题派两专家）、单意图路由、单专家超时降级、循环熔断、事实核验拒答、`submit_route` 严格 schema、`modelRouteFn` 注入 `routeNode`（严格工具绑定 / `ToolChoiceForced` / 高置信直派 / 低置信兜底 / 解析重试）、`planBatches` 分层（链式/合流/未选中依赖/环降级）、规则与模型路由均附着 `Batches`、契约 `Outputs` 写 key / `DependsOn` 裁剪读取 / 排序去重 / span 复用记录 / 多 Outputs / 兜底 key / run 结束 Clear、熔断跨 run 共享与半开并发单探针、探测 panic 兜底释放探测位、组装期缺失 Breaker 的 fail-fast、连续 run 的 usage 增量快照与父账本累计、失败路径冻结、单次 run 预算隔离与 `meteredModel` ctx 记账优先级。
- 生产切真实 Host 模型路由：`--route=model`（`buildRunConfig` 调 `modelRouteFn(metered, defaultContracts, minConf, retry)` 注入 `rc.Route`），`routeNode` 无需改动；未用真实 LLM 验证（Key 401），该注入链路已用桩模型离线验证。

---

## 五、方案四：Stateful（`stateful.go`）生产完善

**样例现状**：`SessionStore` 是内存 map、按"轮"裁剪、摘要器未接 LLM、长期记忆自测里空转。详细背景见 `stage4/STATEFUL_PRODUCTION_PLAN.md`。

### 第 1 步：token 预算裁剪（替代按轮裁剪）— 已在 stage5 实现

- [x] 新增 `TokenCounter` 接口（离线 `runeCounter` 粗估，线上可换 tiktoken 精确计数），见 `budget.go`
- [x] `buildContext` 改为预算感知的窗口裁剪：超轮数**或**超 token 都淘汰最早一轮，被淘汰内容经 `factExtractor` 事实抽取压缩进摘要；`windowTurns` 保留为硬上限兜底
- [x] 摘要自带上限 `capSummary`（占预算一半、按事实行丢弃），因为摘要作为 system 会被 `Budget.trim` 永久保留；无数字时降级为原文拼接，不凭空丢信息
- [x] `Budget.trim` 退化为最后防线：单条超预算跳过而非 break，当前问题无条件保留
- [x] 验收：`TestShortTermMemoryBudgetDrivenTrim` / `TestFactExtractorCompresses` / `TestBudgetTrimSkipsOversizedKeepsShort` + 自测"压缩而非丢弃"项

### 第 2 步：长期记忆接入

- [ ] `StatefulAgent` 增加 `memory *LongTermMemory` 与 `extract func(ctx, msgs) ([]string, error)` 可注入字段
- [ ] 读钩子：`buildContext` 开头按问题 `Recall(ctx, question, k)`，把事实拼成 SystemMessage 放在摘要之前
- [ ] 写钩子：`RunWithThread` 成功后异步抽取并 `Remember`，独立 goroutine 不阻塞回答；抽取失败只记日志
- [ ] 防污染：只在出现结论信号（用户偏好、显式确认、稳定数字）时写入，不能每轮都写
- [ ] 验收：两个 thread 能召回同一事实；抽取出错不影响本轮问答与原文落库

### 第 3 步：Redis SessionStore（带 TTL 滑动续期）

- [ ] 实现 `History/Append/Clear/Len` 同接口，底层换 Redis（复用 `src/redis-lab` 的 go-redis 依赖）
- [ ] key 用 `agent:session:{threadID}`，value 为消息 JSON 数组；每次访问 `EXPIRE` 刷新 TTL
- [ ] 冷热分层：超 N 天未访问的会话归档到 DB/对象存储，Redis 侧删除，需要时按 threadID 加载
- [ ] 并发：同 thread 并发写用 `WATCH` 或 Lua 保证原子性（进程内 `sync.Mutex` 多实例部署失效）
- [ ] 验收：进程重启后历史仍在；TTL 到期 key 自动消失；归档会话可恢复

### 验收标准

- Store 不裁剪原文、摘要前置、失败降级、thread 隔离四项回归测试保持通过。

---

## 六、横向工程化清单（对应打卡表阶段 5）

以下四类不绑定某个模式，是四种方案共用的底座，建议**先做这一层**，再按业务复杂度选模式。

### 成本

- [x] 单次问答 token 统计（复用 `resp.ResponseMeta.Usage`，Supervisor 已落父子账本 + 增量快照）
- [ ] 按模型单价折算单次问答费用与月度预算告警
- [ ] 设置月度预算告警与单次调用上限

### 延迟

- [ ] 流式输出（首 token < 2s）
- [ ] 完整回答 < 8s（并发执行 / 语义缓存）
- [ ] 加入语义缓存减少重复调用（可复用 stage3 的向量检索）

### 兜底

- [ ] API 超时降级方案
- [ ] 限流重试方案
- [ ] 内容违规过滤与友好提示
- [ ] 绝不让用户看到白屏 / 原始报错

### 可观测

- [ ] 每次调用记录 prompt / token / 耗时 / 工具链
- [ ] 建立简单日志查询或监控面板，多 Agent 场景带 parent span

---

## 七、实施顺序与进度追踪

**建议顺序**：先横向底座（trace、结构化输出、token 预算）→ 方案四 Stateful → 方案一 ReAct → 方案二 Plan → 方案三 Supervisor。理由：前两项是所有模式的依赖，Supervisor 层数最多、失败面最大，放最后。

| 周次  | 阶段                          | 计划 h | 实际 h | 完成度 | 本周关键产出                      | 状态 |
| --- | --------------------------- | ---- | ---- | --- | --------------------------- | -- |
| W13 | 工程化（底座 + Stateful + ReAct）  | 20   |      |     | trace/结构化输出/token 预算 + 方案一四 | ⬜  |
| W14 | 工程化（Plan + Supervisor + 联调） | 20   |      |     | 方案二（`stage5/plan/`）、方案三（`stage5/supervisor/`）均已实现     | ⬜  |

> 本表与根目录 `AI应用开发学习计划-打卡表.md` 的 W13/W14 对齐；那份是 Python LangChain 主线，本文件是 Go/Eino 对照线的工程化计划。

---

## 八、明确未覆盖（诚实边界）

以下是本计划**尚未包含**的内容，避免把方案误当成全部落地：

- 人工确认 / 敏感信息过滤（写长期记忆前的内容安全审查）
- 多租户隔离与配额的完整性（仅在 Supervisor 和 SessionStore 里点出改动点）
- 真正的监控面板搭建（本计划只到"日志可查询"）
- 方案四（Stateful 三步优化）仍是计划，代码未实施
- 方案一（ReAct，`stage5/`）、方案二（Plan，`stage5/plan/`）、方案三（Supervisor，`stage5/supervisor/`）均已实现，但未用真实 LLM 验证（Key 返回 401），全部为离线验证
- 方案三的路由评测集目前 9 条（README 目标为每类 30-50 条），规则基线 0 误派但样本量偏小；熔断状态挂在 specialist 实例上跨 run 有效，进程重启后重置
- 方案二的缓存/断点已支持 Redis/MySQL/SQLite，但 Redis/MySQL 真机未实测（离线用 miniredis 与 SQLite 内存库验证）；断点 CAS 已实现并覆盖并发合并，但同一 runID 的 Question 必须与首次规划一致（冲突直接拒绝）；CAS 只保证断点不互相覆盖，不保证同一 stepID 被两个进程重复执行时结果一致——业务上仍应避免多执行者抢同一 runID
