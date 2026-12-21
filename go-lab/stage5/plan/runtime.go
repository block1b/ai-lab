// plan/runtime.go — 编排层：runConfig、默认 plan/summarize 实现、单次 Run。
//
// 时间/随机全部可注入，离线单测零成本。run() 每次新建 trace 与 runID，
// 经 context 下发给图节点，彻底隔离并发运行。
package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

// runConfig 一次运行的全部依赖，模型函数可注入 → 离线可测。
type runConfig struct {
	Planner  model.ToolCallingChatModel
	Summer   model.BaseChatModel
	CP       CheckpointStore
	Tools    map[string]tool.InvokableTool
	Usage    *usageAccum
	PlanRetry int         // plan 阶段解析失败重试次数
	MaxRetry  int         // 工具 transient 重试次数
	Timeout   time.Duration
	Backoff   time.Duration

	Cache     ToolCache       // 工具结果缓存，nil 关闭
	CacheTTL  time.Duration   // 缓存有效期
	CacheOnly map[string]bool // 可缓存工具白名单

	// planFn / sumFn 可注入，nil 时用真实模型实现
	planFn func(context.Context, string) ([]Step, error)
	sumFn  func(context.Context, string, []*StepResult) (string, error)
}

func (rc runConfig) execCfg() execConfig {
	return execConfig{Tools: rc.Tools, CP: rc.CP, Timeout: rc.Timeout,
		MaxRetry: rc.MaxRetry, Backoff: rc.Backoff,
		Cache: rc.Cache, CacheTTL: rc.CacheTTL, CacheOnly: rc.CacheOnly}
}

// defaultPlanFn 绑定 submit_plan 严格 schema，调用模型规划。
func (rc runConfig) defaultPlanFn(ctx context.Context, question string) ([]Step, error) {
	if rc.Planner == nil {
		return nil, fmt.Errorf("Planner 未配置")
	}
	info, err := planToolInfo()
	if err != nil {
		return nil, err
	}
	bound, err := rc.Planner.WithTools([]*schema.ToolInfo{info})
	if err != nil {
		return nil, err
	}
	prompt, err := buildPlanPrompt(ctx, rc.Tools)
	if err != nil {
		return nil, err
	}
	return planSteps(ctx, bound, prompt, question, rc.PlanRetry)
}

// defaultSumFn 用 Summer 模型做汇总；上下文显式标注失败步骤，prompt 禁止编造。
func (rc runConfig) defaultSumFn(ctx context.Context, question string, results []*StepResult) (string, error) {
	if rc.Summer == nil {
		return "", fmt.Errorf("Summer 未配置")
	}
	resp, err := rc.Summer.Generate(ctx, []*schema.Message{
		schema.SystemMessage("你是财报分析助手。基于执行结果用不超过150字回答问题。" +
			"只能使用结果里出现过的数字，禁止编造；失败或跳过的步骤没有数据，不要把它们当依据。" +
			"若数字不足以得出结论，明确说明缺少什么，不要编答案。"),
		schema.UserMessage(buildSummaryContext(question, results)),
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(resp.Content), nil
}

// buildRunConfig 用默认模型组装 runConfig（真实调用入口）。
// cp 与 cache 由调用方注入，便于切换 mem/file/SQL 断点和 mem/Redis 缓存。
func buildRunConfig(ctx context.Context, cp CheckpointStore, cache ToolCache) (*runConfig, error) {
	temp := float32(0)
	cm, err := newChatModel(ctx, &temp)
	if err != nil {
		return nil, err
	}
	tcm, ok := cm.(model.ToolCallingChatModel)
	if !ok {
		return nil, fmt.Errorf("模型不支持 ToolCallingChatModel")
	}
	usage := &usageAccum{}
	metered := &meteredModel{ToolCallingChatModel: tcm, usage: usage}
	tools, err := buildTools()
	if err != nil {
		return nil, err
	}
	return &runConfig{
		Planner: metered, Summer: metered, CP: cp, Tools: tools, Usage: usage,
		PlanRetry: 1, MaxRetry: 1, Timeout: 3 * time.Second, Backoff: 100 * time.Millisecond,
		Cache: cache, CacheTTL: 5 * time.Minute,
		CacheOnly: map[string]bool{"calculate": true, "growth_rate": true, "get_metric": true, "rag_search": true},
	}, nil
}

// run 执行一轮 Plan 流程。runID 由调用方传入（断点 key）；每次新建独立 trace。
func run(ctx context.Context, rc runConfig, runID, question string) (planReply, *PlanTrace, error) {
	trace := newPlanTrace(runID, rc.Usage)
	// 注入本次独立的 trace 与 runID；req.Ctx 供图节点取 runID。
	reqCtx := withTrace(ctx, trace)
	reqCtx = context.WithValue(reqCtx, runIDCtxKey{}, runID)

	// 方案 A：前置读断点。只要同 runID 的快照已固化 DAG，就注入 request 让
	// planNode 直接复用——跳过 LLM，也杜绝两次规划结果漂移导致的断点失配。
	var resume *StepSnapshot
	if rc.CP != nil {
		snap, err := rc.CP.Load(reqCtx, runID)
		if err != nil {
			return planReply{}, trace, err
		}
		if snap != nil && len(snap.Steps) > 0 {
			resume = snap
		}
	}

	if rc.planFn == nil {
		rc.planFn = rc.defaultPlanFn
	}
	if rc.sumFn == nil {
		rc.sumFn = rc.defaultSumFn
	}
	runnable, err := buildPlanGraph(rc)
	if err != nil {
		return planReply{}, trace, err
	}
	req := planRequest{Ctx: reqCtx, Question: question, Resume: resume}
	nodeCtx := context.WithValue(reqCtx, requestCtxKey{}, req)
	reply, err := runnable.Invoke(nodeCtx, req)
	return reply, trace, err
}

// nowFn 可注入时钟，便于离线测试控制耗时。
var nowFn = time.Now
