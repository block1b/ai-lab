# 方案一 ReAct 生产完善：两份实现对比

> **历史快照，仅供回看**：本文记录当时的双实现对比，此后不再新增对比内容。
> 当前实现已整体收敛到 `stage5/` 根目录，按职责拆分为多文件、与所有其他 stage 零引用。
> 文中的 `wb/`、`SessionRegistry`、`stage4.NewSessionStore` 等均为当时状态，
> 当前代码以 `stage5/` 下的 `runtime.go` / `session.go` 等文件为准；
> `copilot/` 仅作临时参考。本文只对比工程实现，不含任何面试话术。

---

## 一、方案清单逐项对照

| 清单项 | A 版（Copilot） | B 版（wb） | 差异判断 |
|---|---|---|---|
| StatefulAgent 包装 + 闭包适配 | ✅ `runReact` 内建 `GenerateFunc` 闭包 | ✅ `Run` 注入 `rc.Gen`，可注入可替换 | 持平；B 版依赖注入更利于单测 |
| 读路径 `Trim()/Get()` + 摘要前置 | ✅ 走 `stateful.go` | ✅ 显式展开 `ShortTermMemory`，等价 | A 版复用现成封装更简洁 |
| Store 只追加原文 | ✅ | ✅ 成功才 `Append` | 持平 |
| 工具白名单 | ✅ `selectTools`，硬编码中文关键词表 | ✅ `ToolSelector` 接口 + `BigramSelector` 按工具描述 2-gram 打分 | **B 版可配置**：换领域语料不用改关键词表 |
| 工具包执行器 timeout + 幂等键 + 错误分级 | ⚠️ 自写 `governedTool` 装饰器，有 timeout；**无幂等键**；错误分级靠字符串匹配 | ✅ Eino 官方 `ToolCallMiddlewares`，timeout + `sha256` 幂等键 + typed `ErrClass` | **B 版补齐幂等键**，且用框架扩展点而非自包装 |
| 可重试才重试 / 业务错误回填 | ✅ `isRetryable` 字符串匹配，可重试 2 次 | ✅ `classify` 用 `errors.Is`/`net.Error` 优先、字符串兜底；错误转字符串回填不中断 agent | B 版分类更稳；A 版把 `context.DeadlineExceeded` 也算可重试，全局超时后仍重试一次 |
| 结构化收口（强制数字与来源） | ⚠️ `validateFinalAnswer` 用 regex 从自由文本抽 `结论：` 等字段；缺字段只在答案末尾**贴一句提示**，不重生成 | ✅ `submit_answer` 工具 + `ToolReturnDirectly` + 校验失败**反馈重试** | **B 版是真正的 Structured Output 闭环**；A 版是事后文本解析 |
| token 总预算 + 全局 deadline | ✅ 全局 `context.WithTimeout`；但预算只查入口 question 与出口 prompt+answer 的 rune 粗估，且出口检查是事后（钱已花） | ✅ `Budget.Trim` 在读路径按**组装后完整上下文**裁剪；`meteredModel` 从 `ResponseMeta.Usage` 累加**真实 token**（每轮 LLM 调用都记账） | **B 版预算作用在真正决定成本的地方**；A 版是事后粗估，历史消息/工具结果未计入 |
| trace 记录工具名/参数/耗时/token | ⚠️ 记 name/duration/error，**无参数**（只在错误包装里截断 input）、token 是粗估 | ✅ `Step{Name, Args, Duration, Error, Cached}` + 真实 Usage 快照 | B 版参数与真实 token 都进 trace |

---

## 二、几个关键分叉，为什么这么选

### 1. 会话状态：A 版有一个会让多轮对话失效的问题

A 版在 `runReact` 内部每次都执行：

```go
store := stage4.NewSessionStore(4)
sa := stage4.NewStatefulAgent(..., store)
```

每次请求都是**全新的 store**。虽然对外传了 `--react-thread u1`，但同一个 thread 的第二次请求读不到第一次的历史——`threadID` 形同虚设。离线自测没有覆盖多轮复用，所以没暴露出来。

B 版用进程级注册表，按 threadID 复用 store：

```go
func (r *SessionRegistry) Get(threadID string) *stage4.SessionStore {
    if s, ok := r.stores[threadID]; ok { return s }
    s := stage4.NewSessionStore(6)
    r.stores[threadID] = s
    return s
}
```

自测里用 `same == again` 断言同 thread 返回同一 store，并断言 `Store.Len == 2`（一问一答落库）。生产换成 Redis 只需替换 `Get`，上层不变。

> 诚实边界：进程级注册表在多实例部署下仍不共享，真正生产必须换 Redis（对应方案四第 3 步）。两版都还没做到这一步。

### 2. 结构化收口：regex 抽字段 vs 工具强制提交

A 版让模型自由输出文本，再用正则匹配 `结论：`/`数字与证据：` 等标签；缺字段时把提示 append 到答案里：

```go
answer = fmt.Sprintf("%s\n\n结构化收口修正：...当前缺少字段: %s。", answer, ...)
```

这有两个问题：一是模型没有义务按标签输出，regex 命中率不可控；二是"修正"只是贴提示，没有让模型真的重做。

B 版把输出契约做成工具的 Schema（`SubmitInput` 带 `jsonschema` tag 与 `Validate()`），配 `ToolReturnDirectly` 让 agent 一调用就返回，再在外层校验、失败反馈重试：

```go
ToolReturnDirectly: map[string]struct{}{"submit_answer": {}},
...
ans, perr := parseAnswer(last)
if perr != nil {
    msgs = append(msgs,
        schema.AssistantMessage(last, nil),
        schema.UserMessage("上次提交未通过校验："+perr.Error()+"。请重新调用 submit_answer，修正字段。"))
}
```

自测注入假 Gen：第一次返回缺字段的坏 JSON、第二次返回合法 JSON，断言 `Attempts == 2`，验证重试闭环真的成立。这与 stage2 的 `extractor.go` 是同一套路。

### 3. token 预算：事后粗估 vs 事前裁剪 + 真实记账

A 版用 `estimateTokens`（rune/4）只在入口和出口检查，出口检查发生在 Agent 跑完之后——此时调用已经计费，超预算只能报错返回，钱已经花了；而且历史消息、工具返回结果都没算进 prompt。

B 版做两件事：
- **事前**：`Budget.Trim` 作用在喂给模型的完整消息序列上，system 保留、其余按预算从新到旧保留，超限的历史被裁掉。
- **记账**：`meteredModel` 包装 `ToolCallingChatModel`，拦截每次 `Generate`，从 `ResponseMeta.Usage` 累加真实 prompt/completion token。`WithTools` 返回新实例时把同一个 `UsageAccum` 指针传下去，否则绑定工具后记账会丢。

### 4. 工具治理：自写装饰器 vs 官方中间件

A 版自己实现 `governedTool` 包装 `InvokableTool`。能跑，但和 Eino 的工具调度（并行执行、回调、ToolArgumentsHandler）是两套体系。

B 版用 `compose.ToolsNodeConfig.ToolCallMiddlewares`，中间件签名里能拿到 `input.Arguments` 和 `input.CallID`，天然记录参数；错误统一转成字符串结果回填（`return &ToolOutput{Result: msg}, nil`），不会触发 `CompositeInterrupt` 中断整个 ReAct 循环。幂等键用 `name + 规范化 JSON 参数` 的 SHA-256，参数字段顺序不同也命中同一 key（自测断言）。

---

## 三、两版共同未覆盖

- 都**没有接真实 LLM 验证**：仓库 `stage1/.env` 的 Key 返回 401，所有验证都是离线假数据/脚本模型。真实模型下 `submit_answer` 的遵守率、`BigramSelector` 的召回率都未测。
- 都没有流式输出、语义缓存、内容过滤（属于阶段5横向清单，不在方案一范围内）。
- 都没有多租户隔离、监控面板。
- A 版无幂等键；B 版的幂等缓存只在单次 Run 生命周期内（`NewIdempotency()` 每次 Run 新建），跨请求去重未实现。

---

## 四、怎么跑

```bash
cd src/ai-lab/go-lab

# A 版（Copilot）
go build ./stage5
go run ./stage5 --react-selftest
go run ./stage5 --react-thread u1 "分析2024年营收增长和风险"   # 需有效 Key

# B 版（wb）
go build ./stage5/wb
go run ./stage5/wb --wb-selftest
go run ./stage5/wb --wb-thread u1 "分析2024年营收增长和风险"   # 需有效 Key
```

自测覆盖项（B 版）：预算裁剪、幂等键规范化、错误分级、结构化合法/拒收、收口重试、原文落库、会话复用、白名单选择，共 8 项。

`go test ./stage5/wb -v` 另有 5 个单元测试全绿：业务错误回填不中断 agent、瞬时错误重试 + 幂等命中不重复执行、预算裁剪保留 system/最新消息、结构化拒收无数字证据、thread 会话复用与隔离。
