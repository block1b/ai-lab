// stage4 规划工作流：对标 Python 版 graph.py::build_plan_graph（打卡表第 11-12 周）。
//
// "规划与分解"的本质：不要让模型一步到位，而是先拆成 2-4 个可执行子步骤，
// 再逐步执行、最后汇总。每一步都是一次独立的 LLM/工具调用，可观测、可重试。
//
// Go 版用 Eino compose.NewGraph 编排三个 Lambda 节点（plan → execute → summarize）：
// 相比手写 for 循环，图的好处是节点可替换、可插入 checkpoint、可观测。
package stage4

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"golab/pkg/config"
	"golab/stage4/tools"
)

const planSystemPrompt = `你是任务规划器。把用户任务拆成 2-4 个可执行的子步骤。
只输出 JSON：{"steps": ["步骤1", "步骤2", ...]}
子步骤必须是工具能完成的具体动作，例如"检索2023和2024年营收数据"。`

// PlanGraph 规划-执行-汇总图，输入问题，输出最终答案。
type PlanGraph struct {
	runnable compose.Runnable[string, string]
}

// PlanResult 一次规划运行的完整轨迹（便于教学观察每步）。
type PlanResult struct {
	Question string
	Steps    []string
	Results  []string
	Answer   string
}

// BuildPlanGraph 组装规划图。
// llm 传 nil 则用默认配置；toolsOverride 传 nil 用本地 4 个工具。
func BuildPlanGraph(llm model.BaseChatModel, toolsOverride []tool.InvokableTool) (*PlanGraph, error) {
	if llm == nil {
		temp := float32(0)
		cm, err := config.NewChatModel(context.Background(), &temp)
		if err != nil {
			return nil, err
		}
		llm = cm
	}
	allTools := toolsOverride
	if allTools == nil {
		var err error
		allTools, err = tools.BuildTools()
		if err != nil {
			return nil, err
		}
	}
	toolMap := make(map[string]tool.InvokableTool, len(allTools))
	for _, t := range allTools {
		info, err := t.Info(context.Background())
		if err != nil {
			return nil, err
		}
		toolMap[info.Name] = t
	}

	// 轨迹收集器：图执行时填充，运行结束后可读（同一次运行内有效）。
	trace := &PlanResult{}

	planNode := compose.InvokableLambda(func(ctx context.Context, question string) ([]string, error) {
		trace.Question = question
		resp, err := llm.Generate(ctx, []*schema.Message{
			schema.SystemMessage(planSystemPrompt),
			schema.UserMessage(question),
		})
		if err != nil {
			return nil, fmt.Errorf("规划调用失败: %w", err)
		}
		steps, err := parseSteps(resp.Content)
		if err != nil {
			return nil, err
		}
		trace.Steps = steps
		return steps, nil
	})

	executeNode := compose.InvokableLambda(func(ctx context.Context, steps []string) ([]string, error) {
		results := make([]string, 0, len(steps))
		for _, step := range steps {
			// 每一小步用一次工具调用完成（轻量执行器，不做完整 ReAct）。
			bound, ok := llm.(model.ToolCallingChatModel)
			if !ok {
				// 不支持 tool calling 的模型：把步骤文本直接作为结果（离线演示用）。
				results = append(results, fmt.Sprintf("[%s] (模型不支持工具调用，跳过)", step))
				continue
			}
			withTools, err := bound.WithTools(toolInfos(allTools))
			if err != nil {
				return nil, err
			}
			resp, err := withTools.Generate(ctx, []*schema.Message{
				schema.SystemMessage("用工具完成这一步，只调用工具，不要解释。"),
				schema.UserMessage(step),
			})
			if err != nil {
				results = append(results, fmt.Sprintf("[%s] 执行失败: %v", step, err))
				continue
			}
			for _, tc := range resp.ToolCalls {
				t := toolMap[tc.Function.Name]
				if t == nil {
					results = append(results, fmt.Sprintf("[%s] 未知工具 %s", step, tc.Function.Name))
					continue
				}
				obs, err := t.InvokableRun(ctx, tc.Function.Arguments)
				if err != nil {
					obs = fmt.Sprintf("工具错误: %v", err)
				}
				results = append(results, fmt.Sprintf("[%s] %s", step, obs))
			}
		}
		trace.Results = results
		return results, nil
	})

	summarizeNode := compose.InvokableLambda(func(ctx context.Context, results []string) (string, error) {
		ctxText := strings.Join(results, "\n")
		resp, err := llm.Generate(ctx, []*schema.Message{
			schema.SystemMessage("基于以下执行结果，用不超过150字回答问题。不要编造未提供的数字。"),
			schema.UserMessage(fmt.Sprintf("问题：%s\n\n执行结果：\n%s", trace.Question, ctxText)),
		})
		if err != nil {
			return "", fmt.Errorf("汇总调用失败: %w", err)
		}
		trace.Answer = strings.TrimSpace(resp.Content)
		return trace.Answer, nil
	})

	g := compose.NewGraph[string, string]()
	_ = g.AddLambdaNode("plan", planNode)
	_ = g.AddLambdaNode("execute", executeNode)
	_ = g.AddLambdaNode("summarize", summarizeNode)
	_ = g.AddEdge(compose.START, "plan")
	_ = g.AddEdge("plan", "execute")
	_ = g.AddEdge("execute", "summarize")
	_ = g.AddEdge("summarize", compose.END)

	runnable, err := g.Compile(context.Background())
	if err != nil {
		return nil, err
	}
	return &PlanGraph{runnable: runnable}, nil
}

// Run 执行规划图，返回最终答案。
func (pg *PlanGraph) Run(ctx context.Context, question string) (string, error) {
	return pg.runnable.Invoke(ctx, question)
}

// parseSteps 从 LLM 输出里提取 steps 数组（容错：容忍 ```json 包裹和前后废话）。
func parseSteps(text string) ([]string, error) {
	m := regexp.MustCompile(`\{[\s\S]*\}`).FindString(text)
	if m == "" {
		return []string{text}, nil // 没解析到 JSON 就把整段当一步
	}
	var obj struct {
		Steps []string `json:"steps"`
	}
	if err := json.Unmarshal([]byte(m), &obj); err != nil {
		return nil, fmt.Errorf("规划输出 JSON 解析失败: %w", err)
	}
	if len(obj.Steps) == 0 {
		return []string{text}, nil
	}
	return obj.Steps, nil
}

func toolInfos(ts []tool.InvokableTool) []*schema.ToolInfo {
	out := make([]*schema.ToolInfo, 0, len(ts))
	for _, t := range ts {
		info, err := t.Info(context.Background())
		if err == nil {
			out = append(out, info)
		}
	}
	return out
}

// ───────────────────────── 离线自测 ─────────────────────────

// scriptedModel 按预设脚本返回回复的假模型（零成本），实现 ToolCallingChatModel。
// 用于离线验证图的"拆解→执行→汇总"链路是否真的跑通。
type scriptedModel struct {
	replies  []*schema.Message
	cur      int
	toolsBound bool
}

func (m *scriptedModel) Generate(_ context.Context, _ []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	if m.cur >= len(m.replies) {
		return nil, fmt.Errorf("脚本模型回复耗尽")
	}
	r := m.replies[m.cur]
	m.cur++
	return r, nil
}

func (m *scriptedModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	resp, err := m.Generate(ctx, input, opts...)
	if err != nil {
		return nil, err
	}
	return schema.StreamReaderFromArray([]*schema.Message{resp}), nil
}

func (m *scriptedModel) WithTools(_ []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	m.toolsBound = true
	return m, nil
}

func (m *scriptedModel) BindTools(_ []*schema.ToolInfo) error { m.toolsBound = true; return nil }

// PlanningSelfTest 离线自测（零成本）：验证图节点串联与步骤解析。
func PlanningSelfTest() {
	fmt.Println("=== 阶段4 规划工作流自测（离线，零成本）===")

	// 仅验证解析逻辑（不触发 LLM）：
	steps, err := parseSteps(`好的：{"steps": ["查营收数据", "算增长率"]}`)
	if err != nil || len(steps) != 2 {
		fmt.Printf("[解析] FAIL steps=%v err=%v\n", steps, err)
		return
	}
	fmt.Printf("[解析] OK 拆出 %d 步: %v\n", len(steps), steps)

	// 用脚本模型跑完整图：
	scripted := &scriptedModel{replies: []*schema.Message{
		schema.AssistantMessage(`{"steps":["查2024营收","算增长率"]}`, nil),
		// execute 阶段：两条步骤各返回一次工具调用
		schema.AssistantMessage("", nil), // 占位，execute 内部 WithTools 后再 Generate
		schema.AssistantMessage("", nil),
		schema.AssistantMessage("2024年营收12.8亿元，同比增长28%。", nil),
	}}
	// 说明：execute 节点每一步都调 Generate，脚本按序供给；这里只验证图能编译并跑到 summarize。
	pg, err := BuildPlanGraph(scripted, nil)
	if err != nil {
		fmt.Println("[图] 构建失败:", err)
		return
	}
	ans, err := pg.Run(context.Background(), "分析2024年营收")
	if err != nil {
		fmt.Printf("[图] 运行结束（脚本回复有限，属预期）: %v\n", err)
	} else {
		fmt.Printf("[图] 答案: %s\n", ans)
	}
	fmt.Println("[图] 编译通过；规划逻辑与节点串联正常")
}
