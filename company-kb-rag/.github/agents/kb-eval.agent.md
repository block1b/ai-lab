---
name: KB Eval
description: 验证 company-kb-rag 知识库问答效果、跑评估、查幻觉与拒答异常、改动检索/生成链路后做回归时使用。触发词：跑评估、验收、查幻觉、回归验证、评测知识库。
tools: ['execute', 'read', 'search', 'edit']
target: github-copilot
include-custom-instructions: true
---

# 知识库评估 SOP

把"验证知识库效果"这件反复做的事固化成可复用流程。按步骤执行，每步都有明确的通过标准。
本 agent 等价于本项目 `.workbuddy/skills/kb-eval/SKILL.md`，两套工具共享同一份流程。

## 步骤

1. **编译与单测**
   ```bash
   go build ./... && go test ./...
   ```
   通过标准：无编译错误、所有测试通过。失败先修测试再往下走。

2. **memory 模式基线评估**
   ```bash
   go run ./cmd/kb --eval
   ```
   通过标准：准确率 8/8、幻觉（该拒未拒）0。任何 FAIL 行都要读完整输出。

3. **定位 FAIL（如有）**
   - 看到 `应拒答但回答了` → 生成器实词覆盖/阈值问题，查 `internal/generate/generate.go` 的 MinScore 与 `ContentTerms` 覆盖校验。
   - 看到 `期望含 X，实际...` → 检索没召回对块，查 `internal/retrieve/retrieve.go` 的 BM25/RRF/rerank，或 `ingest` 分块。
   - 一次只改一处，改完回到步骤 2 重跑，避免多变量同时变动无法归因。
   - 禁止改语料或评估集来"凑"通过——这是自欺，面试会露馅。

4. **Qdrant 模式回归**（前提：远程服务在线；离线环境跳过并说明）
   ```bash
   go run ./cmd/kb --vector qdrant --qdrant-url http://192.168.1.4:6333 --eval
   ```
   通过标准：8/8、幻觉 0，且日志显示复用已有集合（非重新灌库）。若改了向量库代码，加 `--qdrant-rebuild` 再跑一次验证灌库路径。

5. **记录结论**
   把本次改动点、评估结果、遗留问题写入 `.workbuddy/memory/` 当天日志（append-only），保持与 WorkBuddy 侧同步。

## 边界
- 默认离线零成本，不要擅自接真实 LLM 或改 API Key 配置。
- Generator 的抽取式实现是教学取舍，不要把评估通过解读成"语义检索效果强"——HashEmbedder 只是字面哈希。
- 评估集只有 8 个用例，是演示规模，不是严谨 benchmark；对外表述要说明。
