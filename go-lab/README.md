# go-lab：用 Go（Eino）重写的学习前 4 阶段

与仓库里的 Python 版 `stage1/` ~ `stage4/` **并存对照**——同一套概念，两种语言实现。
适合你对照着看"LangChain 的概念在 Go 里叫什么"。

## 一、技术栈

| 项 | 选型 | 说明 |
|---|---|---|
| 框架 | **Eino** v0.9.23（字节 CloudWeGo） | Go 原生泛型设计，组件/编排对应 LangChain 概念 |
| 模型接入 | `eino-ext/components/model/openai` | 走千问 OpenAI 兼容端点，复用 `stage1/.env` |
| Embedding | `eino-ext/components/embedding/openai` | text-embedding-v3，自动分批 ≤10 条 |
| 工具 Schema | `utils.InferTool` + struct tag | Go 版的 Pydantic：tag 自动生成 JSON Schema |
| Agent | `flow/agent/react.NewAgent` | Eino 内置 ReAct，MaxStep 是防死循环护栏 |
| MCP | `mark3labs/mcp-go` v1.5.0 | Streamable HTTP 远程传输；stdio 只能本机，已弃 |
| 向量库 | 自写内存实现 | Eino 无内置内存库；纯 Go 余弦相似度 40 行，零额外依赖 |

Go 版本：go.mod 声明 1.25.5（mcp-go 要求），本机 go1.23.4 会自动切到已装的 1.26.11 工具链。

## 二、目录结构

```
go-lab/
├── go.mod / go.sum
├── pkg/config/           # 共享配置：读 stage1/.env、构造 ChatModel/Embedder
├── stage1/               # LLM 调用基础
│   ├── main.go           # CLI：单次/交互/温度/流式 + token 统计
│   └── experiments/      # temperature 对比、流式实验
├── stage2/               # 结构化输出
│   ├── schema.go         # ReviewExtract + Validate（Go 版 Pydantic）
│   ├── prompts.go        # 结构化 Prompt + few-shot
│   ├── extractor.go      # tool calling 承载结构化输出 + 错误反馈重试
│   └── cmd/              # --demo 本地校验 / --eval 批量验收
├── stage3/               # RAG 五环节
│   ├── corpus.go         # 15 篇文档 + 41 个标注问题
│   ├── chunking.go       # 固定 / 语义分块
│   ├── vectorstore.go    # 内存向量库 + 余弦相似度
│   ├── retrieval.go      # 向量 / BM25 / 混合 RRF
│   ├── rag.go            # LLM 重排 + 带引用生成
│   ├── retrieval_test.go # 离线 Recall 测试（哈希假向量，零成本）
│   └── cmd/              # --chunk / --recall / 问答
└── stage4/               # Agent 核心
    ├── tools/finance.go  # 4 个工具（计算器/增长率/指标/检索）
    ├── agent.go          # Eino ReAct Agent（9-10 周）
    ├── memory.go         # ★ 短期/长期记忆（11-12 周）
    ├── planning.go       # ★ 规划-执行-汇总图（11-12 周）
    ├── stateful.go       # ★ 有状态会话 thread_id 隔离（11-12 周）
    ├── supervisor.go     # ★ Host-Specialist 多 Agent（11-12 周）
    ├── acceptance.go     # 财报验收判定
    ├── mcp/              # MCP Server（Streamable HTTP，可跨机器）
    ├── mcpclient/        # 桥接包：远程 MCP 工具 → Eino InvokableTool
    ├── mcpcheck/         # MCP Client 联调 CLI（零成本）
    └── cmd/              # --tools / --selftest / --mode / --mcp
└── stage5/               # 工程化：四种模式生产完善方案（W13-14，仅计划未实现）
    └── README.md         # ReAct / Plan / Supervisor / Stateful 四套方案 + 任务清单 + 验收
```

## 三、Go vs Python 概念对照（重点）

| Python（LangChain） | Go（Eino） | 备注 |
|---|---|---|
| `ChatOpenAI` | `openai.NewChatModel(ctx, cfg)` | 都走 OpenAI 兼容端点 |
| `SystemMessage / HumanMessage` | `schema.SystemMessage / UserMessage` | 消息抽象一致 |
| `llm.invoke()` | `cm.Generate(ctx, msgs)` | 同步调用 |
| `llm.stream()` | `cm.Stream(ctx, msgs)` → `StreamReader.Recv()` | 流式 |
| `response_metadata["token_usage"]` | `resp.ResponseMeta.Usage` | token 统计 |
| `Pydantic BaseModel` | `struct + json tag + Validate()` | Go 靠显式校验函数 |
| `with_structured_output()` | `WithTools()` + 强制调用提交工具 | Eino 无直接等价 API，用 function calling 承载 |
| `@tool` 装饰器 | `utils.InferTool(fn, struct)` | tag 自动生成 JSON Schema |
| `InMemoryVectorStore` | 自写 `InMemoryStore` | Eino 无内置内存库 |
| `BM25Retriever` | 自写 `BM25Retriever` | 都按中文单字+2-gram |
| `create_react_agent` | `react.NewAgent(ctx, cfg)` | MaxStep=护栏 |
| `LangGraph StateGraph` | `compose.NewGraph` | 规划图 plan→execute→summarize |
| `InMemorySaver` + thread_id | 自写 `SessionStore`（threadID→消息） | 更透明：手动带历史喂 Agent |
| `create_react_agent(checkpointer=...)` | `StatefulAgent` + `GenerateFunc` | 用闭包适配 *react.Agent |
| 主管 Agent + 路由工具 | `host.NewMultiAgent`（Host-Specialist） | Eino 官方多 Agent 模式 |
| 短期记忆窗口 + 摘要 | `ShortTermMemory.Trim/Get` | 按"轮"裁剪，摘要塞回 system |
| 长期记忆向量库 | `LongTermMemory.Remember/Recall` | 与 stage3 RAG 同机制 |
| `with_structured_output` 的重试 | 手写 for 循环 + 错误反馈 | Go 版完全透明 |

### MCP 两种传输：为什么换掉 stdio

- **stdio**：Client 用 `os/exec` 把 Server 拉起当子进程，走 stdin/stdout 管道。只能**同一台机器**，且 Server 必须是 Client 的子进程。Python 版 client.py 用这个，适合教学演示但没法跨机器。
- **Streamable HTTP**（本项目采用）：Server 是个 HTTP 端点（默认 `/mcp`），Client 用 URL 连接。**可跨机器、跨语言**，任何支持 MCP 的客户端都能接入。代价是要自己管端口、网络可达性和鉴权。

链路对照（Go 版现在是完整闭环）：

```
本地:  tools.BuildTools() ──────────────────────────► Agent.NewAgent()
远程:  tools.BuildTools() → MCP Server(HTTP) → mcpclient.Connect() → 桥接工具 → Agent.NewAgent(..., bridged)
```

两种工具对 Agent 接口完全一致（都是 `tool.InvokableTool`），差异只在 `InvokableRun` 内部走进程内调用还是 HTTP。`NewAgent` 的可变参数 `toolSource` 负责切换。

### jsonschema tag 与 Validate：描述层 + 执行层

`tools/finance.go` 里 struct 字段的 tag：

```go
type MetricInput struct {
    Year   int    `json:"year" jsonschema:"required,enum=2023,enum=2024" jsonschema_description:"年份，仅 2023 或 2024"`
    Metric string `json:"metric" jsonschema:"required,enum=revenue,enum=net_profit,..." jsonschema_description:"指标名"`
}
```

- `json` tag：参数在 JSON 里的键名，模型按这个名字生成参数。
- `jsonschema` tag：`required` / `enum` 生成 JSON Schema 发给模型，让模型知道哪些必填、值域是什么。**注意 `description` 必须写独立的 `jsonschema_description` tag**——内嵌中文逗号会被 tag 解析器按逗号切坏（Eino 官方约定）。
- **`Validate()`（validate.go）才是真正执行的校验**：tag 只生成描述，不会拦住模型传来的非法值。每个 Input 都有 `Validate()`，工具函数第一行调用它，收集全部违规项一次返回，方便模型一轮改对。

两层缺一不可：tag 让模型**少犯错**（看得懂参数契约），Validate 让错误**跑不掉**（越界值进不了业务逻辑）。这就是 Go 版 Pydantic 的对应物——Pydantic 一个 `BaseModel` 同时干这两件事，Go 要靠 tag + 显式 Validate 两个文件配合。

类型错误（string 传成 int）由 `InferTool` 反序列化时拦截；值域错误（年份 1900、指标 bogus、除数为 0、括号不配对、表达式含字母）全由 `Validate()` 拦截。测试见 `stage4/tools/validate_test.go`。

### 阶段 4 第 11-12 周：记忆 / 规划 / 协作

对应打卡表第 11-12 周的四项任务，Go 版均已实现（对标 Python `memory.py` + `graph.py`）：

| 任务 | 文件 | 核心机制 |
|---|---|---|
| 短期 + 长期记忆 | `memory.go` | 短期按"轮"裁剪窗口 + 摘要塞回 system；长期用向量库存对话结论（复用 stage3 余弦） |
| 任务规划与分解 | `planning.go` | `compose.NewGraph` 三节点 plan→execute→summarize；LLM 输出 JSON 步骤，逐步调工具 |
| 有状态工作流 | `stateful.go` | `SessionStore` 忠实存原文；读路径用 `ShortTermMemory` 窗口+摘要组装 prompt（= InMemorySaver 的透明版） |
| 多 Agent 协作 | `supervisor.go` | Eino 官方 `host.NewMultiAgent`：主管用工具调用分派给检索员 / 计算员两个 ReAct 子 Agent |

**三个关键设计取舍**：

1. **有状态为什么不用 Eino checkpoint？** `react.Agent` 暴露了 `ExportGraph()`，但 checkpoint store 必须在 `Compile()` 期注入，而 Agent 内部已编译好。与其强行拆开重编译，不如自己管 `threadID→[]Message`——这正是 `InMemorySaver` 的本质，只是写在明面上，教学时看得见每轮带了哪些历史。生产环境把 `SessionStore` 换成 Redis 即可，接口不变。
2. **多 Agent 为什么用 host 包而不照抄 Python 的路由工具？** Python 版手写 `ask_researcher`/`ask_calculator` 两个工具做分派；Eino 的 `host` 包把"转交专家"直接建模成工具调用，且单意图直返、多意图自动 Summarizer 汇总，一句话里"既检索又计算"也能处理。两者概念同源，Go 版用了框架更规范的实现。
3. **会话历史为什么不在 `Append` 里做摘要？** 早期版本在写路径按 `maxTurns` 硬裁剪，超窗口的历史永久丢失。现在分两层：`SessionStore` 是 source of truth，只忠实追加原文，保证可恢复/回放/换摘要策略；`StatefulAgent.RunWithThread` 在读路径复用 `ShortTermMemory.Trim/Get` 做窗口裁剪，摘要前置为 SystemMessage，摘要器（可注入 LLM）失败时降级为原文拼接兜底——对话不中断、原文不丢。摘要是"渲染视图"，不是"改写数据库"。另外写锁内调 LLM 是反模式：`Append` 持有 `s.mu.Lock()`，把几百毫秒的 LLM 调用塞进去会阻塞整个 store 的读写。

**面试回答示范**（被问"超过窗口的历史怎么处理"）：

> 我把会话状态分两层：checkpointer 层忠实存原文，保证可恢复和回放；上下文层在读路径做窗口裁剪和摘要，把归档摘要作为 system message 前置。摘要不在写路径做，一是保持存储可逆，二是避免把 LLM 调用塞进写锁。摘要失败就降级成原文拼接，宁可多占 token 也不丢信息。按"轮"裁剪是简化版，真实系统应按 token 预算裁剪。

**离线自测**（零成本，无需 API Key）：

```bash
go run ./stage4/cmd --selftest memory      # 窗口裁剪 + 摘要 + 向量取回
go run ./stage4/cmd --selftest plan        # 脚本模型跑通 拆解→执行→汇总
go run ./stage4/cmd --selftest stateful    # thread 隔离 + Store 全文 + 读路径窗口/摘要
go test ./stage4 -v                        # 6 个单测：含"摘要失败不丢原文"回归
go run ./stage4/cmd --selftest supervisor  # 工具分组 + Host-Specialist 契约
go run ./stage4/cmd --selftest all         # 全部
```

真实运行（需有效 Key）：`--mode react|plan|supervisor|stateful`，其中 stateful 用 `--thread` 指定会话。

## 四、怎么跑

所有命令在 `go-lab/` 目录下执行。**零成本命令不需要 API Key**。

```bash
cd src/ai-lab/go-lab

# 全量编译（逐包，避免 ./... 通配符卡顿）
for p in ./pkg/config ./stage1 ./stage1/experiments ./stage2 ./stage2/cmd \
         ./stage3 ./stage3/cmd ./stage4 ./stage4/cmd ./stage4/tools \
         ./stage4/mcp ./stage4/mcpclient ./stage4/mcpcheck; do
  go build "$p" || break
done

# 离线验证（零成本）
go test ./stage3 -v                        # BM25/混合检索 Recall + 分块
go run ./stage2/cmd --demo                 # Pydantic 式校验演示
go run ./stage3/cmd --chunk                # 分块对比
go run ./stage4/cmd --tools                # 工具自测 + 安全拦截
go test ./stage4/tools -v                 # 参数校验单测（值域/非空/多错误聚合/Schema enum）
go run ./stage4/cmd --selftest all         # 11-12 周：记忆/规划/有状态/多Agent 四项自测

# MCP 远程工具联调（零成本，需两个终端）
# 终端 1：启动 MCP Server（Streamable HTTP，可跨机器）
go run ./stage4/mcp --addr 127.0.0.1:18080
# 终端 2：client 发现工具 + 跨进程调用
go run ./stage4/mcpcheck --url http://127.0.0.1:18080/mcp \
  --call growth_rate --args '{"current":12.8,"previous":10}'

# 真实调用（需 stage1/.env 的 Key 有效）
go run ./stage1 "什么是 RAG？"
go run ./stage1 --stream "解释 RAG"
go run ./stage1/experiments --exp temperature
go run ./stage3/cmd --recall               # Recall@5（真实 embedding）
go run ./stage3/cmd --mode hybrid --rerank "防水等级是多少"
go run ./stage2/cmd --eval 20              # 格式正确率验收
go run ./stage4/cmd "分析 2024 年营收增长情况"           # 本地工具 Agent
go run ./stage4/cmd --mcp "分析 2024 年营收增长情况"     # 远程 MCP 工具 Agent（需先起 server）
go run ./stage4/cmd --mode plan "分析 2024 年营收增长情况"      # 规划-执行-汇总图
go run ./stage4/cmd --mode supervisor "分析营收和风险"          # 多 Agent 协作
go run ./stage4/cmd --mode stateful --thread u1 "第一问"        # 有状态会话（同 thread 记住上下文）
```

## 五、当前环境与已知状态

- **离线验证结果**：BM25 Recall@5 = 41/41（100%）；混合检索（哈希假向量）= 40/41（97.6%）；4 个工具调用与安全拦截全部通过；MCP Streamable HTTP 跨进程发现 4 工具 + 3 个工具远程调用实测通过；11-12 周四项自测（记忆/规划/有状态/多 Agent）全部通过，规划图用脚本模型跑通完整 拆解→执行→汇总；`stage4` 6 个单测覆盖"Store 不裁剪原文 / 摘要前置 system / 摘要失败降级不丢原文 / thread 隔离"。
- **API Key**：仓库 `stage1/.env` 的 `sk-ws-` Key 目前返回 401，所以真实模型调用（stage1/2/3/4 的在线功能）尚未实测——换好 Key 即可跑。
- **Go 工具链**：本机 go1.23.4 因 mcp-go 要求会自动切到 1.26.11（已安装）。若不想升级 mcp-go，可降到 support go1.23 的旧版本。
- **卡点经验**：`go build ./...` 在本机会偶发 SIGTERM，改用逐包 `go build <具体路径>` 稳定通过；`go run` 首次编译也可能超时，先 build 成 exe 再跑更稳。

## 六、与 Python 版的关系

- Python 版是**主线学习材料**（资料、教程最丰富），Go 版是**对照实现**（Eino 是 Go 生态生产首选）。
- 两份语料、验收指标、设计思路一致，方便逐段比对"同一个 RAG 在两种语言里怎么写"。
- 后续阶段 5-6（工程化上线）两个版本可以各自独立推进。Go 版阶段 5 的工程化计划见 `stage5/README.md`——四种 Agent 模式（ReAct / Plan / Supervisor / Stateful）的生产完善方案，按打卡表第 13-14 周对齐，当前仅计划未改代码。
