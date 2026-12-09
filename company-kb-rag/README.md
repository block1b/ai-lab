# 企业知识库 RAG 系统（Go + Eino）

一个可运行、可评估、可写进简历的企业知识库问答项目。对标中科曙光 J14547 岗位 JD：
大模型应用后端 / Agent 运行时 / RAG 工程化 / MCP / 模型网关 / 成本治理 / 可观测。

## 快速开始

```bash
cd company-kb-rag

go run ./cmd/kb --demo       # 离线跑通完整链路（零成本、无需 API Key）
go run ./cmd/kb --eval       # 运行评估集：准确率/拒答率/幻觉率
go run ./cmd/kb --ask "年假怎么算"   # 单次问答

# MCP Streamable HTTP（跨进程/跨机器）
go run ./cmd/kb --serve --addr 127.0.0.1:18080
# 客户端用标准 MCP 协议连 http://127.0.0.1:18080/mcp，发现 kb_search / kb_retrieve 两个工具

# 切换到 Qdrant 向量库（真实远程向量检索）
# named volume 而非 bind mount：macOS 上 bind mount 走 FUSE，Qdrant 会报数据损坏警告
docker run -d --name qdrant --restart unless-stopped \
  -p 6333:6333 -p 6334:6334 -v qdrant_storage:/qdrant/storage qdrant/qdrant
go run ./cmd/kb --vector qdrant --qdrant-url http://192.168.1.4:6333 --eval
go run ./cmd/kb --vector qdrant --qdrant-url http://192.168.1.4:6333 --ask "年假怎么算"
go run ./cmd/kb --vector qdrant --qdrant-url http://192.168.1.4:6333 --qdrant-rebuild --eval
```

无需配置即可运行：默认 `--vector memory` 用进程内向量库 + 离线哈希向量 + 抽取式生成器。
接真实模型只需把 `HashEmbedder` 换成 `EinoEmbedder`、`ExtractiveGenerator` 换成 `LLMGenerator`（接口一致，业务层零改动）。
切换向量库同理：memory 与 qdrant 都实现 `VectorSearcher`，`HybridRetriever` 及后面的代码一行不改。

## 架构

```
文档(4篇模拟制度) 
   → ingest: 按章节分块 + metadata(section)
   → embed:  HashEmbedder(离线) / EinoEmbedder(真实)  ← 可插拔
   → retrieve: VectorSearcher(memory/qdrant) 向量召回 + BM25召回 → RRF融合 → KeywordReranker重排
   → gateway: 限流 → 语义缓存(guard防串味) → 模型路由 → 成本计量
   → generate: 带引用生成 / 拒答判定 / 实词覆盖校验
   → runtime: 循环检测/超时/重试/部分失败降级/紧急停止（Agent 护栏）
   → pipeline: 全链路编排 + 引用溯源校验 + 结构化日志
   → MCP: kb_search / kb_retrieve 两个标准工具
```

## 关键设计（面试可讲的点）

| 设计 | 为什么这么做 | 对应 JD |
|---|---|---|
| `Source#idx` 做块 ID | RRF 融合靠唯一 ID 把"向量第3名"和"BM25第1名"认成同一块，否则分数加不起来 | RAG 检索 |
| 混合检索 RRF | 向量和 BM25 分数尺度不同不能加权平均；RRF 只看排名，免归一化 | 检索+重排 |
| 维度一致性校验 | 查询向量与索引维度不符时，余弦会静默算错——启动时立刻报错 | 稳定性 |
| **VectorSearcher 接口** | 向量召回抽象成 Search/Dim/Name 三方法；memory 与 qdrant 双实现，检索层与存储解耦 | 平台化/可扩展 |
| **Qdrant REST 客户端** | 纯 net/http 实现建集合/批量 upsert/count/search；payload 内嵌完整 Chunk，检索一次拿回原文不回查 | 向量库落地 |
| **实词覆盖判拒答** | "公司/多少/怎么"这类虚词造成假相关；过滤后覆盖率不足就拒答 | 幻觉防控 |
| 语义缓存 guard token | "2023年利润"不能命中"2024年利润"缓存——数字/年份必须精确一致 | 缓存+成本治理 |
| 引用溯源校验 | 答案里的 chunk_id 必须真实存在于检索结果，否则丢弃 | Faithfulness |
| 部分失败降级 | 多步工作流中单步失败不中断全流程，记录降级继续执行 | 带副作用工作流 |
| 紧急停止 / 循环检测 | 参数指纹去重 + 外部 Abort 回调，防止 Agent 死循环或跑飞 | Agent 运行时 |

## 项目结构

```
internal/
  model/       数据结构 + Bigrams/ContentTerms/Stopwords 工具
  ingest/      文档加载 + 章节分块
  embed/       Embedder 接口 + 离线哈希 / Eino 两种实现
  retrieve/    VectorSearcher 接口 + 内存/Qdrant 双实现 + BM25 + RRF + 重排
  generate/    生成器接口 + 抽取式(离线/降级) + LLM 实现
  runtime/     Agent 护栏（超时/重试/循环/降级/急停）
  gateway/     成本/限流/语义缓存/路由/统计
  obs/         JSONL 日志 + 聚合指标 + 脱敏
  pipeline/    全链路编排门面
  mcp/         MCP Streamable HTTP Server
cmd/kb/        CLI: demo / ask / eval / serve + --vector 开关
data/docs/     4 篇模拟制度语料（员工手册/报销/产品/API）
```

## 当前验证状态

- 全包编译通过（Go 1.25.5），`go test ./...` 全绿
- `--demo` 离线全链路正常，含拒答演示
- `--eval` 评估集 8/8 准确率，拒答判定正确，幻觉 0（memory 与 qdrant 后端均验证）
- Qdrant 客户端：`httptest` 假服务覆盖建集合/upsert/count/search/重建/维度校验/连接报错
- MCP 跨进程：发现 2 个工具，`kb_search` 真实调用返回结果 + 引用
- **真实 Qdrant 实例已联调**（macOS OrbStack + Qdrant 1.x，远程 `192.168.1.4:6333`）：
  - 首次 `--qdrant-rebuild --eval` 灌入 16 个点，8/8、幻觉 0
  - 二次不带 rebuild 的 `--eval` 命中已有 16 点、跳过灌库，8/8、幻觉 0，证明数据真实持久化
  - `GET /collections/company_kb` 返回 `status=green`、`points_count=16`、`size=256`、`distance=Cosine`

> 说明：本项目是**学习/演示性质的个人实践项目**，语料为模拟数据，生成器离线版为抽取式实现。
> 真实生产还需接入线上 LLM、鉴权体系，并把模拟语料换成实际知识库。

### 联调踩坑记录

1. **count 端点必须用 POST**：Qdrant 1.x 起 `POST /collections/{c}/points/count`，老的 `GET` 会被路由匹配成"按 ID 取 point"，报
   `Wrong input: Can not recognize "count" as point id`。`httptest` 假服务没断言 HTTP 方法，所以单测全绿也发现不了，
   只有真实实例才暴露。现在假服务已加方法断言，回归会被测出来。
2. **macOS 别用 bind mount**：`-v ~/qdrant/storage:/qdrant/storage` 走 VirtioFS/FUSE，Qdrant 启动报
   `FUSE filesystems may cause data corruption`。改用 named volume（`qdrant_storage:/qdrant/storage`）即可。
3. **Docker Desktop 与 OrbStack 是两个独立 daemon**：`open -a OrbStack` 会自动把 docker context 切到 orbstack。
   当前生效 context 用 `docker context show` 看；`*:6333` 表示监听所有网卡，局域网可直连，无需 SSH 隧道。
