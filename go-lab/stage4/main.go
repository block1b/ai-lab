// stage4 CLI + 工具自测。
//
//   go run ./stage4/cmd --tools                    # 工具层自测（零成本）
//   go run ./stage4/cmd --check "答案文本..."       # 验收判定演示（零成本）
//   go run ./stage4/cmd "分析2024年营收增长情况"    # 本地工具 Agent（需 API）
//   go run ./stage4/cmd --mcp "分析2024年营收增长情况"  # 远程 MCP 工具 Agent（需先起 server）
package stage4

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"golab/stage4/mcpclient"
	"golab/stage4/tools"
)

var (
	flagTools      = flag.Bool("tools", false, "工具层自测，零成本")
	flagCheck      = flag.String("check", "", "验收判定演示，传入答案文本")
	flagMCP        = flag.Bool("mcp", false, "用远程 MCP 工具代替本地工具（需先启动 MCP Server）")
	flagServerURL  = flag.String("server-url", "http://127.0.0.1:18080/mcp", "MCP Server 地址")
	flagSelftest   = flag.String("selftest", "", "离线自测：memory|plan|stateful|supervisor|all（零成本）")
	flagMode       = flag.String("mode", "react", "运行模式：react|plan|supervisor|stateful（需 API）")
	flagThread     = flag.String("thread", "default", "会话 thread_id（--mode stateful 用）")
)

// Main 是 stage4 CLI 入口。
func Main() {
	flag.Parse()
	if *flagTools {
		toolsSelfTest()
		return
	}
	if *flagCheck != "" {
		Check(*flagCheck).Print()
		return
	}
	if *flagSelftest != "" {
		switch *flagSelftest {
		case "memory":
			MemorySelfTest()
		case "plan":
			PlanningSelfTest()
		case "stateful":
			StatefulSelfTest()
		case "supervisor":
			SupervisorSelfTest()
		case "all":
			MemorySelfTest()
			fmt.Println()
			PlanningSelfTest()
			fmt.Println()
			StatefulSelfTest()
			fmt.Println()
			SupervisorSelfTest()
		default:
			fmt.Fprintln(os.Stderr, "未知自测项:", *flagSelftest, "（可选 memory|plan|stateful|supervisor|all）")
			os.Exit(1)
		}
		return
	}
	args := flag.Args()
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "用法: go run ./stage4/cmd \"问题\" | --tools | --check \"答案\" | --selftest all | --mode plan|supervisor|stateful \"问题\"")
		os.Exit(1)
	}
	ctx := context.Background()

	if *flagMCP {
		c, bridged, err := mcpclient.Connect(ctx, *flagServerURL)
		if err != nil {
			fmt.Fprintln(os.Stderr, "连接 MCP Server 失败（先运行 go run ./stage4/mcp/server）:", err)
			os.Exit(1)
		}
		defer c.Close()
		fmt.Fprintf(os.Stderr, "已接入远程 MCP 工具 %d 个: %v\n", len(bridged), toolNames(ctx, bridged))
		ag, err := NewAgent(ctx, 8, bridged)
		if err != nil {
			fmt.Fprintln(os.Stderr, "创建 Agent 失败:", err)
			os.Exit(1)
		}
		ans, err := Run(ctx, ag, strings.Join(args, " "))
		if err != nil {
			fmt.Fprintln(os.Stderr, "Agent 运行失败:", err)
			os.Exit(1)
		}
		fmt.Println("Agent 答案（远程 MCP 工具）:\n" + ans)
		Check(ans).Print()
		return
	}

	question := strings.Join(args, " ")

	switch *flagMode {
	case "plan":
		pg, err := BuildPlanGraph(nil, nil)
		if err != nil {
			fmt.Fprintln(os.Stderr, "创建规划图失败:", err)
			os.Exit(1)
		}
		ans, err := pg.Run(ctx, question)
		if err != nil {
			fmt.Fprintln(os.Stderr, "规划图运行失败:", err)
			os.Exit(1)
		}
		fmt.Println("规划图答案:\n" + ans)

	case "supervisor":
		ma, err := BuildSupervisor(ctx)
		if err != nil {
			fmt.Fprintln(os.Stderr, "创建多 Agent 失败:", err)
			os.Exit(1)
		}
		resp, err := ma.Generate(ctx, []*schema.Message{schema.UserMessage(question)})
		if err != nil {
			fmt.Fprintln(os.Stderr, "多 Agent 运行失败:", err)
			os.Exit(1)
		}
		fmt.Println("多 Agent 答案:\n" + resp.Content)

	case "stateful":
		ag, err := NewAgent(ctx, 8)
		if err != nil {
			fmt.Fprintln(os.Stderr, "创建 Agent 失败:", err)
			os.Exit(1)
		}
		sa := NewStatefulAgent(
			func(c context.Context, msgs []*schema.Message) (*schema.Message, error) {
				return ag.Generate(c, msgs)
			},
			NewSessionStore(6),
		)
		ans, err := sa.RunWithThread(ctx, *flagThread, question)
		if err != nil {
			fmt.Fprintln(os.Stderr, "有状态会话运行失败:", err)
			os.Exit(1)
		}
		fmt.Printf("[会话 %s] 答案:\n%s\n", *flagThread, ans)

	default: // react
		ag, err := NewAgent(ctx, 8)
		if err != nil {
			fmt.Fprintln(os.Stderr, "创建 Agent 失败:", err)
			os.Exit(1)
		}
		ans, err := Run(ctx, ag, question)
		if err != nil {
			fmt.Fprintln(os.Stderr, "Agent 运行失败:", err)
			os.Exit(1)
		}
		fmt.Println("Agent 答案:\n" + ans)
		Check(ans).Print()
	}
}

func toolNames(ctx context.Context, ts []tool.InvokableTool) []string {
	names := make([]string, 0, len(ts))
	for _, t := range ts {
		info, err := t.Info(ctx)
		if err == nil {
			names = append(names, info.Name)
		}
	}
	return names
}

func toolsSelfTest() {
	fmt.Println("=== 工具层自测（零成本）===")
	ctx := context.Background()
	all, err := tools.BuildTools()
	if err != nil {
		fmt.Fprintln(os.Stderr, "构建工具失败:", err)
		return
	}
	fmt.Printf("工具数: %d\n", len(all))
	for _, t := range all {
		info, _ := t.Info(ctx)
		fmt.Printf("  - %s: %s\n", info.Name, truncRunes(info.Desc, 40))
	}

	// 通过 Invoke 直接验证各工具（对标 Python 工具自测）
	cases := []struct {
		name string
		args string
	}{
		{"calculate", `{"expression":"100*1.28"}`},
		{"growth_rate", `{"current":12.8,"previous":10.0}`},
		{"get_metric", `{"year":2024,"metric":"revenue"}`},
		{"rag_search", `{"query":"风险提示 客户集中度"}`},
	}
	for _, c := range cases {
		for _, t := range all {
			info, _ := t.Info(ctx)
			if info.Name != c.name {
				continue
			}
			out, err := t.InvokableRun(ctx, c.args)
			if err != nil {
				fmt.Printf("[%s] 失败: %v\n", c.name, err)
			} else {
				fmt.Printf("[%s] %s\n", c.name, out)
			}
		}
	}

	// 安全测试：恶意表达式应被拦截
	for _, t := range all {
		info, _ := t.Info(ctx)
		if info.Name == "calculate" {
			out, err := t.InvokableRun(ctx, `{"expression":"__import__(\"os\")"}`)
			fmt.Printf("[安全] 恶意表达式: err=%v out=%s\n", err, out)
		}
	}
}

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}
