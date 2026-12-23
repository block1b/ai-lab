// supervisor/graph.go — compose.NewGraph 三节点：route → dispatch → summarize。
//
// 不用 Eino host 包的黑盒 MultiAgent（它把路由编成内部图，无法插入评测/兜底/循环检测），
// 而是自建线性图：路由决策 → 专家并发派发（节点内 goroutine）→ 基于 evidence 汇总。
// 所有运行态经 context 传递（trace / runConfig），不用闭包单例，天然并发隔离。
package main

import (
	"context"

	"github.com/cloudwego/eino/compose"
)

// buildSupervisorGraph 组装三节点图。
func buildSupervisorGraph(rc *runConfig) (compose.Runnable[supRequest, supervisorReply], error) {
	g := compose.NewGraph[supRequest, supervisorReply]()

	routeNode := compose.InvokableLambda(func(ctx context.Context, req supRequest) (routeDecision, error) {
		return routeRequest(ctx, rc, req)
	})
	dispatchNode := compose.InvokableLambda(func(ctx context.Context, decision routeDecision) ([]*expertResult, error) {
		guard := guardFromCtx(ctx)
		if guard == nil {
			guard = newLoopGuard(rc.MaxSteps, rc.MaxTokens, rc.MaxPerExpert, rc.Usage)
		}
		return dispatchSpecialists(ctx, rc, decision, hostSpanID, guard), nil
	})
	sumNode := compose.InvokableLambda(func(ctx context.Context, results []*expertResult) (supervisorReply, error) {
		return summarize(ctx, rc, rc.Question, results)
	})

	if err := g.AddLambdaNode("route", routeNode); err != nil {
		return nil, err
	}
	if err := g.AddLambdaNode("dispatch", dispatchNode); err != nil {
		return nil, err
	}
	if err := g.AddLambdaNode("summarize", sumNode); err != nil {
		return nil, err
	}
	if err := g.AddEdge(compose.START, "route"); err != nil {
		return nil, err
	}
	if err := g.AddEdge("route", "dispatch"); err != nil {
		return nil, err
	}
	if err := g.AddEdge("dispatch", "summarize"); err != nil {
		return nil, err
	}
	if err := g.AddEdge("summarize", compose.END); err != nil {
		return nil, err
	}
	return g.Compile(context.Background())
}
