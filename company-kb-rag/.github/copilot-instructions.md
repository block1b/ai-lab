# company-kb-rag 项目约定

> 常驻层：本文件由 GitHub Copilot 在仓库内自动加载，等价于本项目 `.workbuddy/memory/MEMORY.md`。
> 只放稳定、长期有效的约定；临时进度不写这里。改动任一约定时，请同步更新这两处，保持两套工具共享同一份工程约定。

## 项目定位
- Go + Eino 实现的企业知识库 RAG 演示项目，用于对标 AI 应用后端 JD、写简历、面试讲解。
- 性质是**学习/演示项目**：语料为 4 篇模拟制度文档，生成器离线版为抽取式实现。
- 对外表述（简历、面试、文档）必须诚实说明这个边界，不能吹成生产系统。

## 技术栈
- Go 1.25.5，module 名 `companykb`，依赖 Eino v0.9.23、mcp-go v1.5.0。
- 入口：`cmd/kb/main.go`，参数 `--demo / --ask / --eval / --serve / --vector / --qdrant-*`。
- 向量库双实现：`memory`（默认离线）与 `qdrant`（远程 REST），都实现 `VectorSearcher` 接口。

## 硬约束（改动前必读）
- **离线默认必须可用**：`go run ./cmd/kb --eval` 不得依赖 API Key 或 Docker；默认走 `HashEmbedder` + `ExtractiveGenerator`。
- **HashEmbedder 是字面特征哈希，不是语义向量**：讲解时不能说成语义 embedding。语义版是 `EinoEmbedder`，接口一致可插拔。
- **验收基线不能退化**：`--eval` 必须 8/8、幻觉 0；"注册资本"这类库外问题必须拒答。改动后若退化，先查检索链路再查生成器。
- **Qdrant Count 用 POST**：新版 Qdrant 的 count 端点是 `POST /points/count`，不要改回 GET（会报 `Can not recognize "count" as point id`）。测试里的假服务已断言请求方法。
- **块 ID = `Source#idx`**：RRF 融合靠唯一 ID 把不同召回路径的同块认成一块，不要改成重复 ID。
- **Qdrant 用 named volume**：macOS 上 bind mount 走 FUSE，Qdrant 会报数据损坏警告。

## 可插拔点（换实现不要动业务层）
| 接口 | 现有实现 | 替换目标 |
|---|---|---|
| `Embedder` | `HashEmbedder` | `EinoEmbedder`（真实模型） |
| `Generator` | `ExtractiveGenerator` | `LLMGenerator` |
| `VectorSearcher` | memory / qdrant | 其他向量库 |

## 验收命令
```bash
go build ./... && go test ./...                       # 编译 + 全量单测
go run ./cmd/kb --eval                                # memory 模式，期望 8/8、幻觉 0
go run ./cmd/kb --vector qdrant --qdrant-url http://192.168.1.4:6333 --eval  # qdrant 模式
```

## 关键路径速查
- 检索链路：`internal/retrieve/retrieve.go`（BM25 / RRF / rerank）
- Qdrant 客户端：`internal/retrieve/qdrant.go`
- 生成与拒答：`internal/generate/generate.go`
- 护栏：`internal/runtime/guard.go`；网关：`internal/gateway/gateway.go`
- MCP 工具：`internal/mcp/server.go`（`kb_search` / `kb_retrieve`，Streamable HTTP `/mcp`）

## 编码约定
- 一次只改一处变量，改完立刻重跑验收命令；不要攒多个改动一起验证。
- 禁止改语料或评估集来"凑"通过。
- 新增/修改检索或 Qdrant 逻辑时，同步补 `httptest` 覆盖（含请求方法断言）。
