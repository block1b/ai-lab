# company-kb-rag 项目记忆

> 常驻层：每次在本项目工作时自动加载。只放稳定、长期有效的约定，临时进度写到按日期的日志里。

## 项目定位
- Go + Eino 实现的企业知识库 RAG 演示项目，用于对标 AI 应用后端 JD、写简历、面试讲解。
- 性质是**学习/演示项目**：语料为 4 篇模拟制度文档，生成器离线版为抽取式实现。面试必须诚实说明这个边界，不能吹成生产系统。

## 技术栈
- Go 1.25.5，module 名 `companykb`，依赖 Eino v0.9.23、mcp-go v1.5.0。
- 入口：`cmd/kb/main.go`，参数 `--demo / --ask / --eval / --serve / --vector / --qdrant-*`。
- 向量库双实现：`memory`（默认离线）与 `qdrant`（远程 REST），都实现 `VectorSearcher` 接口。

## 硬约束（改动前必读）
- **离线默认必须可用**：`go run ./cmd/kb --eval` 不得依赖 API Key 或 Docker；默认走 `HashEmbedder` + `ExtractiveGenerator`。
- **HashEmbedder 是字面特征哈希，不是语义向量**：面试讲解时不能说成语义 embedding。语义版是 `EinoEmbedder`，接口一致可插拔。
- **验收基线不能退化**：`--eval` 必须 8/8、幻觉 0；"注册资本"这类库外问题必须拒答。改动后若退化，先查检索链路再查生成器。
- **Qdrant Count 用 POST**：新版 Qdrant 的 count 端点是 `POST /points/count`，别改回 GET（会报 `Can not recognize "count" as point id`）。test 里的假服务已断言方法。
- **块 ID = `Source#idx`**：RRF 融合靠唯一 ID 把不同召回路径的同块认成一块，别改成重复 ID。
- **Qdrant 用 named volume**：macOS 上 bind mount 走 FUSE，Qdrant 报数据损坏警告。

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

## 日志约定
- 每天的工作结论写到 `memory/YYYY-MM-DD.md`（append-only）。
- 稳定下来的约定提炼回本文件；30 天前的日志归档后删除。
