// plan/selftest.go — 离线自测（零成本）：覆盖方案二全部验收点。
//
// 不调用任何真实模型，用注入的 planFn/sumFn 和假工具跑通完整图，
// 验证：DAG 校验、拓扑并发、失败隔离、checkpoint 续跑、trace 并发不串、
// 事实核验拒答、结构化规划解析。
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

func planSelfTest() bool {
	ok := true
	check := func(name string, pass bool, detail string) {
		if pass {
			fmt.Printf("[%s] OK %s\n", name, detail)
		} else {
			fmt.Printf("[%s] FAIL %s\n", name, detail)
			ok = false
		}
	}

	// 1. DAG 校验：环、重复 ID、未知工具、悬空依赖
	cyclic := []Step{
		{ID: "a", Tool: "get_metric", DependsOn: []string{"b"}},
		{ID: "b", Tool: "get_metric", DependsOn: []string{"a"}},
	}
	check("DAG环检测", validateDAG(cyclic) != nil, "环被拒绝")
	good := []Step{
		{ID: "s1", Tool: "get_metric", Args: `{}`},
		{ID: "s2", Tool: "growth_rate", Args: `{}`, DependsOn: []string{"s1"}},
		{ID: "s3", Tool: "rag_search", Args: `{}`},
	}
	check("DAG合法", validateDAG(good) == nil, "合法图通过")
	badTool := []Step{{ID: "x", Tool: "no_such_tool", Args: `{}`}}
	check("工具白名单", validateDAG(badTool) != nil, "未知工具被拒绝")

	// 2. 拓扑分层：s1/s3 同层可并发，s2 在下一层
	layers, err := topoLayers(good)
	layerOK := err == nil && len(layers) == 2 && len(layers[0]) == 2 && len(layers[1]) == 1
	check("拓扑分层", layerOK, fmt.Sprintf("层数=%d", len(layers)))

	// 3. Structured Output 解析：从 submit_plan 的 ToolCall 取 arguments，不读正文
	planArgs := `{"steps":[{"id":"s1","tool":"get_metric","args":"{}"},` +
		`{"id":"s2","tool":"rag_search","args":"{}","depends_on":["s1"]}]}`
	msg := schema.AssistantMessage("随便写的正文JSON {\"steps\":[]}", []schema.ToolCall{
		{Function: schema.FunctionCall{Name: "submit_plan", Arguments: planArgs}},
	})
	steps, err := extractPlan(msg)
	check("结构化规划解析", err == nil && len(steps) == 2, "只读 ToolCalls，正文噪音无效")
	noTool := schema.AssistantMessage(`{"steps":[]}`, nil)
	_, err = extractPlan(noTool)
	check("缺少工具调用拒绝", err != nil, "未调用 submit_plan 被拒")

	// 4. 假工具 + 并发执行 + 失败隔离
	tools := fakeTools()
	cfg := execConfig{Tools: tools, CP: newMemCheckpoint(), Timeout: time.Second, MaxRetry: 0}
	tr := newPlanTrace("selftest-exec", &usageAccum{})
	ctx := withTrace(context.Background(), tr)
	failSteps := []Step{
		{ID: "ok1", Tool: "get_metric", Args: `{"year":2024,"metric":"revenue"}`},
		{ID: "bad", Tool: "growth_rate", Args: `{"previous":0}`}, // 业务错误 → 失败
		{ID: "down", Tool: "rag_search", Args: `{}`, DependsOn: []string{"bad"}}, // 依赖失败 → 跳过
		{ID: "ok2", Tool: "calculate", Args: `{"expression":"1+2"}`},
	}
	results, err := executeDAG(ctx, failSteps, cfg, nil)
	isoOK := err == nil && len(results) == 4 &&
		results[0].Error == "" && results[1].Error != "" &&
		results[2].Skipped && results[3].Error == ""
	check("失败隔离", isoOK, "失败步骤与下游跳过不影响其他步骤")

	// 5. checkpoint 续跑：第一次执行后，第二次全部命中缓存不再调用工具
	cpDir := filepath.Join(os.TempDir(), "plan-selftest-cp")
	_ = os.RemoveAll(cpDir)
	cp, cpErr := newFileCheckpoint(cpDir)
	if cpErr != nil {
		check("checkpoint落盘", false, cpErr.Error())
		return ok
	}
	cfgCP := execConfig{Tools: tools, CP: cp, Timeout: time.Second, MaxRetry: 0}
	snap := &StepSnapshot{RunID: "resume-1", Question: "q", Done: map[string]*StepResult{}}
	one := []Step{{ID: "s1", Tool: "get_metric", Args: `{"year":2024,"metric":"revenue"}`}}
	_, _ = executeDAG(withTrace(context.Background(), newPlanTrace("resume-1", nil)), one, cfgCP, snap)
	saved, err := cp.Load(context.Background(), "resume-1")
	resumeOK := err == nil && saved != nil && saved.Done["s1"] != nil
	check("checkpoint落盘", resumeOK, "runID 为 key 写入文件")
	if resumeOK {
		tr2 := newPlanTrace("resume-2", nil)
		results2, _ := executeDAG(withTrace(context.Background(), tr2), one, cfgCP, saved)
		cached := false
		for _, e := range tr2.snapshot() {
			if e.Phase == "checkpoint" && e.Cached {
				cached = true
			}
		}
		check("断点续跑", len(results2) == 1 && results2[0].Output != "" && cached,
			"已完成步骤命中 checkpoint 缓存，不重复执行")
	}

	// 6. 事实核验：编造数字被拦截
	refs := []*StepResult{{StepID: "s1", Output: "2024 年营收 12.8 亿元"}}
	unbacked, err := verifyFacts("营收 12.8 亿元，净利润 99 亿元", refs)
	check("事实核验", err == nil && len(unbacked) == 1 && unbacked[0] == "99", "无依据数字被识别")

	// 7. trace 并发隔离：20 个并发 run 各自 trace，事件数互不串
	checkConcurrentTraces(check)

	// 8. 完整图：注入 planFn/sumFn，验证 plan→execute→summarize→verify 串通
	rc := runConfig{
		Tools: tools, CP: newMemCheckpoint(), Usage: &usageAccum{},
		Timeout: time.Second,
		planFn: func(_ context.Context, _ string) ([]Step, error) {
			return []Step{{ID: "s1", Tool: "get_metric", Args: `{"year":2024,"metric":"revenue"}`}}, nil
		},
		sumFn: func(_ context.Context, _ string, results []*StepResult) (string, error) {
			return "2024 年营收 12.8 亿元", nil
		},
	}
	reply, trace, err := run(context.Background(), rc, "e2e-1", "2024营收")
	e2eOK := err == nil && !reply.Refused && reply.Answer != "" && len(trace.snapshot()) >= 2
	check("完整图链路", e2eOK, "plan→execute→summarize→verify 串通")

	// 9. 汇总编造数字 → 拒答出口
	rc.sumFn = func(_ context.Context, _ string, _ []*StepResult) (string, error) {
		return "营收 9999 亿元", nil
	}
	reply2, _, err := run(context.Background(), rc, "e2e-2", "2024营收")
	check("事实核验拒答", err == nil && reply2.Refused && len(reply2.Unbacked) > 0, "编造数字触发拒答")

	// 10. 工具结果缓存：同参跨 run 命中，不再调用工具
	cache := newMemCache(32)
	cacheCfg := execConfig{Tools: tools, Cache: cache, CacheTTL: time.Minute, Timeout: time.Second}
	cacheStep := []Step{{ID: "c1", Tool: "calculate", Args: `{"expression":"6*7"}`}}
	_, _ = executeDAG(withTrace(context.Background(), newPlanTrace("cache-1", nil)), cacheStep, cacheCfg, nil)
	ctr := newPlanTrace("cache-2", nil)
	cacheResults, _ := executeDAG(withTrace(context.Background(), ctr), cacheStep, cacheCfg, nil)
	cacheHit := false
	for _, e := range ctr.snapshot() {
		if e.Cached {
			cacheHit = true
		}
	}
	check("工具结果缓存", len(cacheResults) == 1 && cacheResults[0].Cached && cacheHit,
		"同参跨 run 命中缓存，trace 标记 cached")

	// 11. SQL 断点（SQLite 方言）：落盘→回读→续跑命中
	sqlCP, sqlErr := openSQLiteCheckpoint("file:plan-selftest-sql.db?mode=memory&cache=shared")
	if sqlErr != nil {
		check("SQL断点", false, sqlErr.Error())
		return ok
	}
	defer sqlCP.Close()
	sqlCfg := execConfig{Tools: tools, CP: sqlCP, Timeout: time.Second, MaxRetry: 0}
	sqlStep := []Step{{ID: "q1", Tool: "get_metric", Args: `{"year":2024,"metric":"revenue"}`}}
	_, _ = executeDAG(withTrace(context.Background(), newPlanTrace("sql-1", nil)), sqlStep, sqlCfg,
		&StepSnapshot{RunID: "sql-run", Done: map[string]*StepResult{}})
	sqlSnap, sqlErr := sqlCP.Load(context.Background(), "sql-run")
	if sqlErr != nil || sqlSnap == nil || sqlSnap.Done["q1"] == nil {
		check("SQL断点", false, fmt.Sprintf("回读失败: %v", sqlErr))
		return ok
	}
	sqlTr := newPlanTrace("sql-2", nil)
	sqlResults, _ := executeDAG(withTrace(context.Background(), sqlTr), sqlStep, sqlCfg, sqlSnap)
	sqlCached := false
	for _, e := range sqlTr.snapshot() {
		if e.Phase == "checkpoint" && e.Cached {
			sqlCached = true
		}
	}
	check("SQL断点", len(sqlResults) == 1 && sqlCached, "SQLite 落盘续跑命中 checkpoint")

	// 12. 数据依赖：下游参数引用上游结构化输出（get_metric.value → growth_rate.current）
	depSteps := []Step{
		{ID: "m", Tool: "get_metric", Args: `{"year":2024,"metric":"revenue"}`},
		{ID: "g", Tool: "growth_rate", Args: `{"current":"{{m.value}}","previous":10}`, DependsOn: []string{"m"}},
	}
	depCfg := execConfig{Tools: tools, Timeout: time.Second, MaxRetry: 0}
	depResults, _ := executeDAG(withTrace(context.Background(), newPlanTrace("dep", nil)), depSteps, depCfg, nil)
	// revenue=12.8, previous=10 → 增长率 28.0%
	depOK := len(depResults) == 2 && depResults[0].Error == "" && depResults[1].Error == "" &&
		strings.Contains(depResults[1].Output, "28.0%")
	check("参数引用注入", depOK, "get_metric.value 注入 growth_rate.current，算出 28.0%")

	return ok
}

// checkConcurrentTraces 并发 20 个 run，各自 trace 只含自己的事件。
func checkConcurrentTraces(check func(string, bool, string)) {
	const n = 20
	cfg := execConfig{Tools: fakeTools(), CP: nil, Timeout: time.Second, MaxRetry: 0}
	var wg sync.WaitGroup
	bad := 0
	var mu sync.Mutex
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("trace-%d", i)
			tr := newPlanTrace(id, nil)
			ctx := withTrace(context.Background(), tr)
			steps := []Step{{ID: "s", Tool: "calculate", Args: `{"expression":"1+1"}`}}
			executeDAG(ctx, steps, cfg, nil)
			snap := tr.snapshot()
			for _, e := range snap {
				if e.Name != "s" {
					mu.Lock()
					bad++
					mu.Unlock()
				}
			}
		}(i)
	}
	wg.Wait()
	check("trace并发隔离", bad == 0, fmt.Sprintf("%d 个并发 run，串数据事件=%d", n, bad))
}

// fakeTools 用 utils.InferTool 构造真实可调用工具（离线、零成本）。
func fakeTools() map[string]tool.InvokableTool {
	built, err := buildTools()
	if err != nil {
		panic(err)
	}
	return built
}

// errTransient 供单测验证错误分级（transient 关键词）。
var errTransient = errors.New("temporary network error")
