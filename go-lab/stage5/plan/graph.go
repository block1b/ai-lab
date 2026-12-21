// plan/graph.go — compose.NewGraph 串 plan → execute → summarize 三节点。
//
// 与 stage4 同名图的关键差别：
//   1. 不用闭包捕获的单例 trace / PlanResult；上下文经 ctx 传，每次 Run 独立。
//   2. plan 节点用 submit_plan 严格工具调用，不正则抓 JSON。
//   3. execute 节点走 DAG 并发 + checkpoint；summarize 节点做事实核验。
//
// 图的泛型用 planRequest（带 ctx）→ planReply，三个节点共享同一个请求对象。
package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/cloudwego/eino/compose"
)

// planRequest 一次运行的输入，携带本次独立的 trace / ctx。
type planRequest struct {
	Ctx      context.Context
	Question string
	// Resume 由 run() 前置 Load 注入：同一 runID 已有快照时复用其中固化的 Steps。
	// 这样 DAG 在首次规划后就固定，中断重跑不会因 LLM 重新规划而漂移。
	Resume *StepSnapshot
}

// planReply 一次运行的输出。
type planReply struct {
	Answer  string
	Refused bool // 事实核验失败 → 拒答出口
	Unbacked []string
}

// buildPlanGraph 组装可复用的图。runConfig 里放模型/工具/checkpoint 等依赖。
func buildPlanGraph(rc runConfig) (compose.Runnable[planRequest, planReply], error) {
	g := compose.NewGraph[planRequest, planReply]()

	planNode := compose.InvokableLambda(func(ctx context.Context, req planRequest) ([]Step, error) {
		// 方案 A 核心：同一 runID 已有固化 DAG → 直接复用，跳过规划 LLM。
		// 否则重跑时模型重新规划，stepID / args 与旧 Done 失配，断点形同从头跑，
		// 更糟的是 ID 碰巧相同但内容不同会错误复用旧 Output。
		if req.Resume != nil && len(req.Resume.Steps) > 0 {
			if req.Resume.Question != req.Question {
				return nil, fmt.Errorf("runID %q 已绑定问题 %q，不能改用于 %q；请换一个 runID",
					req.runID(), req.Resume.Question, req.Question)
			}
			t := traceFromCtx(ctx)
			t.add(PlanEvent{Phase: "plan", Name: "resume", Cached: true}) // Error 留空，不计入 parseFailures
			return append([]Step(nil), req.Resume.Steps...), nil
		}
		steps, err := rc.planFn(ctx, req.Question)
		if err != nil {
			return nil, err
		}
		// 规划成功立刻固化 DAG：即使后续执行中途被 kill，下次同 runID
		// 重跑也能拿到完全相同的 Steps，断点按 stepID 匹配才可靠。
		if rc.CP != nil {
			snap := &StepSnapshot{RunID: req.runID(), Question: req.Question,
				Steps: append([]Step(nil), steps...), Done: make(map[string]*StepResult)}
			if err := rc.CP.Save(ctx, snap); err != nil {
				return nil, err
			}
		}
		return steps, nil
	})
	execNode := compose.InvokableLambda(func(ctx context.Context, steps []Step) ([]*StepResult, error) {
		req, _ := ctx.Value(requestCtxKey{}).(planRequest)
		snap := req.Resume // run() 前置 Load 的结果；直接调用图时为 nil
		if snap == nil && rc.CP != nil {
			var err error
			snap, err = rc.CP.Load(ctx, req.runID())
			if err != nil {
				return nil, err
			}
		}
		if snap == nil || len(snap.Steps) == 0 {
			snap = &StepSnapshot{RunID: req.runID(), Question: req.Question, Steps: steps,
				Done: make(map[string]*StepResult)}
		} else {
			steps = snap.Steps // 以断点固化的 DAG 为准，避免两个节点看到不同步骤
		}
		return executeDAG(ctx, steps, rc.execCfg(), snap)
	})
	sumNode := compose.InvokableLambda(func(ctx context.Context, results []*StepResult) (planReply, error) {
		req, _ := ctx.Value(requestCtxKey{}).(planRequest)
		answer, err := rc.sumFn(ctx, req.Question, results)
		if err != nil {
			return planReply{}, err
		}
		unbacked, err := verifyFacts(answer, results)
		if err != nil {
			return planReply{}, err
		}
		t := traceFromCtx(ctx)
		t.add(PlanEvent{Phase: "verify", Name: "verifyFacts", Error: strings.Join(unbacked, ",")})
		if len(unbacked) > 0 {
			return planReply{
				Answer: fmt.Sprintf("拒答：以下数字在执行结果中找不到依据：%s。现有数据不足以回答该问题。",
					strings.Join(unbacked, "、")),
				Refused: true, Unbacked: unbacked,
			}, nil
		}
		return planReply{Answer: answer}, nil
	})

	if err := g.AddLambdaNode("plan", planNode); err != nil {
		return nil, err
	}
	if err := g.AddLambdaNode("execute", execNode); err != nil {
		return nil, err
	}
	if err := g.AddLambdaNode("summarize", sumNode); err != nil {
		return nil, err
	}
	for _, e := range [][2]string{
		{compose.START, "plan"}, {"plan", "execute"},
		{"execute", "summarize"}, {"summarize", compose.END},
	} {
		if err := g.AddEdge(e[0], e[1]); err != nil {
			return nil, err
		}
	}
	r, err := g.Compile(context.Background())
	if err != nil {
		return nil, err
	}
	return r, nil
}

type requestCtxKey struct{}

// runID 由 run() 生成并放进 req，节点从 ctx 取，避免闭包共享状态。
func (p planRequest) runID() string {
	if v, ok := p.Ctx.Value(runIDCtxKey{}).(string); ok {
		return v
	}
	return ""
}

type runIDCtxKey struct{}
