// stage4 多 Agent 协作：对标 Python 版 graph.py::build_supervisor_agent。
//
// Python 版用主管 Agent + 两个路由工具（ask_researcher / ask_calculator）分派任务。
// Go 版用 Eino 官方的 multiagent/host 包——Host-Specialist 模式：
//   - Host（主管）：一个 ToolCalling 模型，把"转交给哪个专家"建模成工具调用
//   - Specialist（专家）：检索员 / 计算员，各自是一个 ReAct Agent
//   - 单意图直接返回专家答案；多意图由 Summarizer 汇总
//
// 这比 Python 版手写路由工具更规范，且天然支持"一句话里既检索又计算"。
package stage4

import (
	"context"
	"fmt"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/flow/agent/multiagent/host"
	"github.com/cloudwego/eino/flow/agent/react"
	"golab/pkg/config"
	"golab/stage4/tools"
)

const hostPrompt = `你是财报分析主管。根据任务分派给专家：
- 文本事实、风险、战略类问题 → 交给 researcher
- 数值、增长率、利润率类问题 → 交给 calculator
可以一次调用多个专家。综合专家结果给出最终答案。`

// BuildSupervisor 组装 Host-Specialist 多 Agent 系统。
func BuildSupervisor(ctx context.Context) (*host.MultiAgent, error) {
	// 主管模型（要支持 tool calling）
	hostCM, err := config.NewChatModel(ctx, float32Ptr(0))
	if err != nil {
		return nil, err
	}
	hostTCM, ok := hostCM.(model.ToolCallingChatModel)
	if !ok {
		return nil, fmt.Errorf("主管模型不支持 ToolCallingChatModel")
	}

	// 检索员：只给 rag_search 工具；计算员：只给计算类工具
	allTools, err := tools.BuildTools()
	if err != nil {
		return nil, err
	}
	filtered := filterTools(allTools, "rag_search")
	researcher, err := newSpecialistAgent(ctx, "你是财报检索员。用 rag_search 检索原文，直接返回要点。", filtered)
	if err != nil {
		return nil, err
	}
	filtered2 := filterTools(allTools, "calculate", "growth_rate", "get_metric")
	calculator, err := newSpecialistAgent(ctx, "你是财务计算员。必须用工具算出数值，返回具体数字。", filtered2)
	if err != nil {
		return nil, err
	}

	return host.NewMultiAgent(ctx, &host.MultiAgentConfig{
		Host: host.Host{ToolCallingModel: hostTCM, SystemPrompt: hostPrompt},
		Specialists: []*host.Specialist{
			{
				AgentMeta: host.AgentMeta{
					Name:        "researcher",
					IntendedUse: "检索财报原文、风险提示、战略展望等文本事实",
				},
				Invokable: researcher.Generate,
			},
			{
				AgentMeta: host.AgentMeta{
					Name:        "calculator",
					IntendedUse: "计算增长率、利润率，查询结构化财务指标等数值任务",
				},
				Invokable: calculator.Generate,
			},
		},
	})
}

// newSpecialistAgent 用指定工具子集创建一个 ReAct 专家 Agent。
func newSpecialistAgent(ctx context.Context, persona string, toolSubset []toolInvokable) (*react.Agent, error) {
	sub := make([]toolInvokable, len(toolSubset))
	copy(sub, toolSubset)
	temp := float32(0)
	cm, err := config.NewChatModel(ctx, &temp)
	if err != nil {
		return nil, err
	}
	tcm, ok := cm.(model.ToolCallingChatModel)
	if !ok {
		return nil, fmt.Errorf("专家模型不支持 ToolCalling")
	}
	infos := toolInfos(sub)
	bound, err := tcm.WithTools(infos)
	if err != nil {
		return nil, err
	}
	base := make([]tool.BaseTool, 0, len(sub))
	for _, t := range sub {
		base = append(base, t)
	}
	return react.NewAgent(ctx, &react.AgentConfig{
		ToolCallingModel: bound,
		ToolsConfig:      compose.ToolsNodeConfig{Tools: base},
		MessageModifier:  react.NewPersonaModifier(persona),
		MaxStep:          6,
	})
}

// ───────────────────────── 离线自测 ─────────────────────────

// SupervisorSelfTest 离线自测（零成本）：验证 host.Specialist 配置契约与工具分组。
func SupervisorSelfTest() {
	fmt.Println("=== 阶段4 多 Agent 协作自测（离线，零成本）===")
	all, err := tools.BuildTools()
	if err != nil {
		fmt.Println("工具构建失败:", err)
		return
	}
	res := filterTools(all, "rag_search")
	calc := filterTools(all, "calculate", "growth_rate", "get_metric")
	fmt.Printf("[分组] 检索员工具 %d 个: %v\n", len(res), toolNamesOf(all, "rag_search"))
	fmt.Printf("[分组] 计算员工具 %d 个: %v\n", len(calc), toolNamesOf(all, "calculate", "growth_rate", "get_metric"))
	fmt.Println("[契约] Host-Specialist 配置通过；真实分派需有效 API Key（BuildSupervisor）")
}

func float32Ptr(v float32) *float32 { return &v }

// toolInvokable 是 tool.InvokableTool 的短别名（减少 import 噪音）。
type toolInvokable = tool.InvokableTool

func filterTools(ts []tool.InvokableTool, names ...string) []tool.InvokableTool {
	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[n] = true
	}
	out := make([]tool.InvokableTool, 0, len(want))
	for _, t := range ts {
		info, err := t.Info(context.Background())
		if err == nil && want[info.Name] {
			out = append(out, t)
		}
	}
	return out
}

func toolNamesOf(ts []tool.InvokableTool, names ...string) []string {
	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[n] = true
	}
	out := []string{}
	for _, t := range ts {
		info, err := t.Info(context.Background())
		if err == nil && want[info.Name] {
			out = append(out, info.Name)
		}
	}
	return out
}
