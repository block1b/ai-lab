// stage5/runtime.go — 编排层：Agent 组装与单轮 Run。
//
// 本项目完全自包含：不引用其他 stage 或 pkg，文件按职责拆分：
//
//	config.go / session.go / memory.go / budget.go / trace.go /
//	middleware.go / answer.go / selector.go / tools.go / validate.go
//
// 关键设计：
//  1. 单个 SessionStore 进程内共享，内部按 threadID 隔离，不套外层注册表；
//  2. token 预算作用在组装后的完整上下文，用 ResponseMeta.Usage 记真实账；
//  3. 结构化收口用 submit_answer 工具 + ToolReturnDirectly + 校验失败反馈重试。
package main

import (
	"context"
	"fmt"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/flow/agent/react"
	"github.com/cloudwego/eino/schema"
)

const systemPrompt = `你是财报分析助手。规则：
1. 数值事实必须调用工具获取，禁止凭记忆编造。
2. 完成分析后必须调用 submit_answer 提交最终结果，不要在正文里直接写答案。
3. status=ok 时，evidence 必须包含具体数字与计算过程，source 写明使用的工具名。
4. 若工具结果与问题无关、或不足以得出结论，必须拒绝回答：status 设为 insufficient_evidence，
   conclusion 说明缺少什么数据，evidence 填"无可用数据"，source 填已尝试的工具名，confidence 填 low。
   严禁为了让 evidence 有数字而编造数值。`

// generateFunc 是 Agent 调用的最小适配签名；单测可注入假 Gen。
type generateFunc func(ctx context.Context, msgs []*schema.Message) (*schema.Message, error)

// runConfig 一次运行的全部依赖，全部可注入 → 离线可测。
type runConfig struct {
	Store    *SessionStore
	Budget   Budget
	Selector toolSelector
	Usage    *usageAccum
	Gen      generateFunc // nil 时走真实 Eino Agent
}

// buildAgent 组装带治理中间件的 ReAct Agent，question 参与工具白名单选择。
func buildAgent(ctx context.Context, rc runConfig, trace *RunTrace, cache *callCache,
	question string) (*react.Agent, []string, error) {
	temp := float32(0)
	base, err := newChatModel(ctx, &temp)
	if err != nil {
		return nil, nil, err
	}
	tcm, ok := base.(model.ToolCallingChatModel)
	if !ok {
		return nil, nil, fmt.Errorf("模型不支持 ToolCallingChatModel")
	}
	metered := &meteredModel{ToolCallingChatModel: tcm, usage: rc.Usage}

	all, err := buildTools()
	if err != nil {
		return nil, nil, err
	}
	selected := rc.Selector.Select(ctx, all, question)
	names := make([]string, 0, len(selected))
	for _, t := range selected {
		if info, e := t.Info(ctx); e == nil && info != nil {
			names = append(names, info.Name)
		}
	}

	submit, err := utils.InferTool("submit_answer",
		"提交最终的结构化答案。完成分析后必须调用此工具，不要在正文输出答案。", submitFn)
	if err != nil {
		return nil, nil, err
	}
	selected = append(selected, submit)

	infos := make([]*schema.ToolInfo, 0, len(selected))
	for _, t := range selected {
		info, e := t.Info(ctx)
		if e != nil {
			return nil, nil, e
		}
		infos = append(infos, info)
	}
	bound, err := metered.WithTools(infos)
	if err != nil {
		return nil, nil, err
	}
	baseTools := make([]tool.BaseTool, 0, len(selected))
	for _, t := range selected {
		baseTools = append(baseTools, t)
	}
	ag, err := react.NewAgent(ctx, &react.AgentConfig{
		ToolCallingModel: bound,
		ToolsConfig: compose.ToolsNodeConfig{
			Tools: baseTools,
			ToolCallMiddlewares: []compose.ToolMiddleware{govMiddleware(govConfig{
				ToolTimeout: 3 * time.Second,
				MaxRetry:    1,
				Backoff:     100 * time.Millisecond,
				Trace:       trace,
				Cache:       cache,
			})},
		},
		MessageModifier:    react.NewPersonaModifier(systemPrompt),
		ToolReturnDirectly: map[string]struct{}{"submit_answer": {}},
		MaxStep:            8,
	})
	return ag, names, err
}

// buildContext 读路径压缩：预算感知的窗口裁剪 + 事实抽取摘要。
// 压缩主职责在这里完成，Budget.trim 只作最后防线。
func buildContext(history []*schema.Message, windowTurns, maxTokens int, counter TokenCounter) []*schema.Message {
	window := newShortTermMemory(windowTurns)
	window.maxTokens = maxTokens
	window.counter = counter
	window.summarizer = factExtractor
	for _, m := range history {
		window.add(m)
	}
	window.trim()
	return window.get()
}

// run 在指定 thread 里执行一轮问答。
func run(ctx context.Context, rc runConfig, threadID, question string, maxRetry int) (finalAnswer, *RunTrace, error) {
	trace := newRunTrace(fmt.Sprintf("%d-%s", time.Now().UnixNano(), threadID), rc.Usage)
	cache := newCallCache()

	if rc.Store == nil {
		return finalAnswer{}, trace, fmt.Errorf("runConfig.Store 不能为空：多轮对话依赖共享的 SessionStore")
	}
	store := rc.Store
	msgs := buildContext(store.History(threadID), store.WindowHint(), rc.Budget.MaxTokens, rc.Budget.Counter)
	msgs = append(msgs, schema.UserMessage(question))
	msgs = rc.Budget.trim(msgs) // 兜底：压缩后仍超预算时才生效

	var gen generateFunc = rc.Gen
	if gen == nil {
		ag, _, err := buildAgent(ctx, rc, trace, cache, question)
		if err != nil {
			return finalAnswer{}, trace, err
		}
		gen = func(c context.Context, in []*schema.Message) (*schema.Message, error) {
			return ag.Generate(c, in)
		}
	}

	var last string
	for attempt := 0; attempt <= maxRetry; attempt++ {
		resp, err := gen(ctx, msgs)
		if err != nil {
			return finalAnswer{}, trace, fmt.Errorf("Agent 调用失败: %w", err)
		}
		last = resp.Content
		ans, perr := parseAnswer(last)
		if perr == nil {
			ans.Attempts = attempt + 1
			// Store 只追加原文；摘要在下一轮读路径重算。
			store.Append(threadID,
				schema.UserMessage(question),
				schema.AssistantMessage(ans.Conclusion, nil))
			return ans, trace, nil
		}
		if attempt < maxRetry {
			// 校验失败开放式回灌：不指定"重填 submit_answer"，让模型自行判断
			// 是补调工具取数还是修正格式，避免为过校验而编数字。
			// 外层拿不到 submit_answer 的 toolCallID（ToolReturnDirectly 只回传结果），
			// 故不能伪造 ToolMessage，用带标注的 UserMessage 表达"这是你上次提交的内容"。
			msgs = append(msgs,
				schema.UserMessage("这是你上次 submit_answer 提交的内容："+truncate(last, 400)),
				schema.UserMessage("上次提交未通过校验："+perr.Error()+
					"。请继续分析：若缺少数据，先调用相应工具获取；然后重新提交符合 schema 的答案。"))
			// 反馈追加后重新裁剪：入口只裁一次，重试累积会重新撑大上下文。
			msgs = rc.Budget.trim(msgs)
		}
	}
	return finalAnswer{}, trace, fmt.Errorf("提交 %d 次仍未通过结构化校验，最后输出: %s", maxRetry+1, truncate(last, 200))
}

func truncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}
