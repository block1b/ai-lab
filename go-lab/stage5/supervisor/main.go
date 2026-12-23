// supervisor/main.go — CLI 入口。
//
// 运行（在 go-lab 目录）：
//
//	go run ./stage5/supervisor --selftest                # 离线自测，零成本
//	go test ./stage5/supervisor -v                       # 单元测试，零成本
//	go run ./stage5/supervisor --eval                    # 路由评测集，零成本
//	go run ./stage5/supervisor --route=model "分析2024营收和风险"  # 真实 Host 模型路由，需有效 Key
//	go run ./stage5/supervisor "分析2024营收和风险"        # 真实调用，需有效 Key
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/cloudwego/eino/components/model"
)

var (
	flagSelftest = flag.Bool("selftest", false, "离线自测，零成本")
	flagEval     = flag.Bool("eval", false, "路由评测集，零成本")
	flagTenant   = flag.String("tenant", "default", "租户 ID")
	flagScopes   = flag.String("scopes", "finance:read,corpus:read", "已授予 scope，逗号分隔")
	flagMinConf  = flag.Float64("min-conf", 0.6, "路由最低置信度，低于则兜底")
	flagRouteMode = flag.String("route", "rule", "路由实现：rule（契约规则基线）/ model（真实 Host 模型 submit_route）")
)

func scopesFromCSV(s string) map[string]bool {
	out := map[string]bool{}
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out[p] = true
		}
	}
	return out
}

// buildRunConfig 用默认真实依赖组装 runConfig（供 CLI 真实调用）。
func buildRunConfig(ctx context.Context) (*runConfig, error) {
	all, err := buildTools()
	if err != nil {
		return nil, err
	}
	usage := &usageAccum{}
	hostCM, err := newChatModel(ctx, float32Ptr(0))
	if err != nil {
		return nil, err
	}
	tcm, ok := hostCM.(model.ToolCallingChatModel)
	if !ok {
		return nil, fmt.Errorf("Host 模型不支持 ToolCalling")
	}
	metered := &meteredModel{ToolCallingChatModel: tcm, usage: usage}

	// 注册两类专家 + 各自工具白名单与 persona。
	// 熔断状态按专家独立、跨 run 共享，必须在组装期初始化（run() 只读不写）。
	breakerThreshold, breakerCooldown := 3, 30*time.Second
	specs := []*specialist{
		{
			Name:     "researcher",
			Contract: mustContract(defaultContracts, "researcher"),
			Persona: personaResearcher,
			AllowedTools: []string{"rag_search"},
			Breaker:      newBreaker(breakerThreshold, breakerCooldown),
		},
		{
			Name:     "calculator",
			Contract: mustContract(defaultContracts, "calculator"),
			Persona: personaCalculator,
			AllowedTools: []string{"calculate", "growth_rate", "get_metric"},
			Breaker:      newBreaker(breakerThreshold, breakerCooldown),
		},
	}
	sumCM, err := newChatModel(ctx, float32Ptr(0))
	if err != nil {
		return nil, err
	}
	rc := &runConfig{
		AllTools: all, Perms: defaultToolPerms, Contracts: defaultContracts,
		Blackboard: newMemBlackboard(), Usage: usage,
		MinConfidence: *flagMinConf, RouteRetry: 1,
		SpecialistTimeout: 15 * time.Second,
		MaxSteps: 12, MaxTokens: 0, MaxPerExpert: 2,
		MaxSpecialistStep: 6,
		baseHost: metered, specialists: specs,
		Sum: defaultSumFn(sumCM),
		ReqCtx: requestContext{Tenant: *flagTenant, Scopes: scopesFromCSV(*flagScopes)},
	}
	// 生产注入点：routeNode 只认 runConfig.Route，传入 modelRouteFn 即切到真实 Host 模型路由。
	switch *flagRouteMode {
	case "rule":
		// 保持 nil：routeRequest 走 ruleRoute 离线基线
	case "model":
		route, err := modelRouteFn(metered, defaultContracts, *flagMinConf, rc.RouteRetry)
		if err != nil {
			return nil, err
		}
		rc.Route = route
	default:
		return nil, fmt.Errorf("未知路由实现 %q，可选 rule / model", *flagRouteMode)
	}
	return rc, nil
}

const (
	personaResearcher = "你是财报检索员。用 rag_search 检索原文。最后必须只输出一个 JSON 对象：" +
		"{\"answer\":\"结论\",\"evidence\":\"引用的原文事实\",\"source\":\"rag_search\",\"confidence\":0-1}" +
		"。不要输出 JSON 之外的文字。"
	personaCalculator = "你是财务计算员。必须用工具算出数值。最后必须只输出一个 JSON 对象：" +
		"{\"answer\":\"结论\",\"evidence\":\"含数字的证据\",\"source\":\"工具名\",\"confidence\":0-1}" +
		"。不要输出 JSON 之外的文字。"
)

func mustContract(list []RouteContract, name string) RouteContract {
	c, ok := contractByName(list, name)
	if !ok {
		panic("缺少专家契约: " + name)
	}
	return c
}

func float32Ptr(v float32) *float32 { return &v }

func main() {
	flag.Parse()
	if *flagSelftest {
		if supervisorSelfTest() {
			fmt.Println("stage5 Supervisor 生产实现自测：PASS")
			return
		}
		fmt.Println("stage5 Supervisor 生产实现自测：FAIL")
		os.Exit(1)
	}
	if *flagEval {
		rep := evaluateRouting(defaultRouteEvalSet,
			routeContext{Contracts: defaultContracts, MinConfidence: *flagMinConf}, nil)
		fmt.Println("路由评测（规则基线）：")
		fmt.Printf("total=%d correct=%d misroute=%d error=%d misroute_rate=%.2f\n",
			rep.Total, rep.Correct, rep.Misroute, rep.Error, rep.MisrouteRate)
		for _, d := range rep.Details {
			mark := "OK"
			if !d.OK {
				mark = "MISS"
			}
			fmt.Printf("  [%s] %q want=%v got=%v %s\n", mark, d.Question, d.Want, d.Got, d.Reason)
		}
		return
	}
	question := strings.TrimSpace(strings.Join(flag.Args(), " "))
	if question == "" {
		fmt.Fprintln(os.Stderr, "用法：go run ./stage5/supervisor [--selftest|--eval] [--tenant t] [--scopes s] \"问题\"")
		os.Exit(1)
	}
	rc, err := buildRunConfig(context.Background())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	runID := fmt.Sprintf("sup-%d", time.Now().UnixNano())
	started := time.Now()
	reply, tr, err := run(context.Background(), rc, runID, question)
	if err != nil {
		fmt.Fprintf(os.Stderr, "运行失败: %v\n", err)
		printSupTrace(tr)
		os.Exit(1)
	}
	fmt.Println(marshalReply(reply))
	printSupTrace(tr)
	fmt.Printf("[elapsed] %s\n", time.Since(started))
}

func printSupTrace(t *SupTrace) {
	if t == nil {
		return
	}
	fmt.Printf("[trace] run=%s spans=%d\n", t.RunID, len(t.Snapshot()))
	for _, s := range t.Snapshot() {
		mark := ""
		if s.Specialist != "" {
			mark = " spec=" + s.Specialist
		}
		if s.Error != "" {
			fmt.Printf("  - span%d<-%d %s%s status=%s err=%s\n", s.ID, s.ParentID, s.Phase, mark, s.Status, s.Error)
		} else {
			fmt.Printf("  - span%d<-%d %s%s status=%s %s\n", s.ID, s.ParentID, s.Phase, mark, s.Status, s.Duration)
		}
	}
	u := t.UsageSnapshot()
	fmt.Printf("[usage] prompt=%d completion=%d calls=%d total=%d\n", u.Prompt, u.Completion, u.Calls, u.total())
}
