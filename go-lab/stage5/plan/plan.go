// plan/plan.go — 规划节点：Structured Output 产出 Step DAG，替代 stage4 的正则抓取。
//
// 做法与方案一的 submit_answer 同构：把输出契约做成 submit_plan 工具的严格 JSON Schema，
// 模型只能按 schema 吐工具调用，arguments 直接 json.Unmarshal 到 planInput，不再用正则
// 从正文里抠 JSON。解析/校验失败把错误回灌重试，失败次数记进 trace 供监控。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/schema"
)

const planSystemPrompt = `你是任务规划器。把用户问题拆成 1-4 个可执行的财报分析步骤。
必须调用 submit_plan 工具提交计划，不要在正文写 JSON。
每步指定唯一 id、tool（只能取 calculate/growth_rate/get_metric/rag_search）、args（工具参数的 JSON 字符串）、depends_on（依赖的步骤 id，无依赖填空数组）。
用 depends_on 表达先后关系：无依赖的步骤会被并发执行，不要给它们人为串上依赖。`

// submitPlan 是 submit_plan 工具的实现：只把入参原样序列化回工具结果；
// 真正的 DAG 校验在 planSteps 里做（拿到原始结构，错误信息可读）。
func submitPlan(_ context.Context, in *planInput) (string, error) {
	b, err := json.Marshal(in)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// planToolInfo 由 InferTool 反射 planInput 的 jsonschema tag 生成严格 schema。
// steps 元素的所有字段 required、tool 用 enum 约束在允许列表内。
func planToolInfo() (*schema.ToolInfo, error) {
	tl, err := utils.InferTool("submit_plan", "提交任务拆解后的步骤 DAG", submitPlan)
	if err != nil {
		return nil, err
	}
	return tl.Info(context.Background())
}

// planSteps 调用模型规划，返回校验通过的 DAG。
// maxRetry 次内解析/校验失败会把错误回灌给模型重试；仍失败则返回 error 让上层降级。
func planSteps(ctx context.Context, bound model.ToolCallingChatModel, question string,
	maxRetry int) ([]Step, error) {
	t := traceFromCtx(ctx)
	msgs := []*schema.Message{
		schema.SystemMessage(planSystemPrompt),
		schema.UserMessage(question),
	}

	var lastErr error
	for attempt := 0; attempt <= maxRetry; attempt++ {
		started := nowFn()
		resp, err := bound.Generate(ctx, msgs)
		if err != nil {
			return nil, fmt.Errorf("规划模型调用失败: %w", err)
		}

		steps, perr := extractPlan(resp)
		if perr == nil {
			t.add(PlanEvent{Phase: "plan", Name: "submit_plan", Duration: nowFn().Sub(started)})
			return steps, nil
		}

		lastErr = perr
		t.add(PlanEvent{Phase: "plan", Name: "submit_plan", Duration: nowFn().Sub(started), Error: perr.Error()})
		if attempt < maxRetry {
			// 回灌：带上模型这次的原始输出 + 具体错误，让它改。注意不指定"重填哪一步"，
			// 让模型自行判断是补依赖还是换工具，避免为过校验而编造步骤。
			msgs = append(msgs, resp,
				schema.UserMessage("上次 submit_plan 未通过校验："+perr.Error()+
					"。请重新调用 submit_plan，提交符合 schema 且无环的步骤 DAG。"))
		}
	}
	return nil, fmt.Errorf("规划 %d 次仍未通过校验，最后错误: %w", maxRetry+1, lastErr)
}

// extractPlan 从模型回复里取 submit_plan 的 arguments 并解析、校验。
// 与 stage4 parseSteps 的本质区别：不读 Content、不用正则，只读 ToolCalls。
func extractPlan(resp *schema.Message) ([]Step, error) {
	if resp == nil {
		return nil, fmt.Errorf("模型回复为空")
	}
	var args string
	// ?_! 模型可能调用了多个工具，按约定只取 submit_plan 的参数
	for _, tc := range resp.ToolCalls {
		if tc.Function.Name == "submit_plan" {
			args = tc.Function.Arguments
			break
		}
	}
	if args == "" {
		return nil, fmt.Errorf("模型未调用 submit_plan 工具（Content=%q）", truncatePlan(strings.TrimSpace(resp.Content), 120))
	}
	var in planInput
	if err := json.Unmarshal([]byte(args), &in); err != nil {
		return nil, fmt.Errorf("submit_plan 参数不是合法 JSON: %w", err)
	}
	if err := validateDAG(in.Steps); err != nil {
		return nil, err
	}
	return in.Steps, nil
}

func truncatePlan(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}
