// MCP Client 联调 CLI：连接远程 MCP Server，发现工具并可跨进程直接调用。
//
// 运行（需先启动 server）：
//   go run ./stage4/mcp --addr 127.0.0.1:18080
//   go run ./stage4/mcpcheck --url http://127.0.0.1:18080/mcp
//   go run ./stage4/mcpcheck --call growth_rate --args '{"current":12.8,"previous":10}'
//
// 复用逻辑在 golab/stage4/mcpclient，Agent 走 MCP 时用的是同一个包。
// 零成本联调不需要 API Key——这正好验证"跨进程通信"本身。
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"

	"github.com/cloudwego/eino/components/tool"
	"golab/stage4/mcpclient"
)

func main() {
	url := flag.String("url", "http://127.0.0.1:18080/mcp", "远程 MCP Server 地址")
	call := flag.String("call", "", "直接调用指定工具名（用于零 Key 联调）")
	args := flag.String("args", "{}", "工具参数 JSON，配合 --call 使用")
	flag.Parse()

	ctx := context.Background()
	c, bridged, err := mcpclient.Connect(ctx, *url)
	if err != nil {
		fmt.Fprintln(os.Stderr, "连接失败:", err)
		os.Exit(1)
	}
	defer c.Close()

	fmt.Printf("已发现 %d 个远程工具：\n", len(bridged))
	for _, t := range bridged {
		info, _ := t.Info(ctx)
		fmt.Printf("  - %s: %s\n", info.Name, info.Desc)
	}

	if *call == "" {
		log.Println("未指定 --call，仅做工具发现。加 --call <工具名> --args '{...}' 可跨进程调用。")
		return
	}
	var target tool.InvokableTool
	for _, t := range bridged {
		info, _ := t.Info(ctx)
		if info.Name == *call {
			target = t
			break
		}
	}
	if target == nil {
		fmt.Fprintf(os.Stderr, "工具 %s 不存在\n", *call)
		os.Exit(1)
	}
	out, err := target.InvokableRun(ctx, *args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "调用失败:", err)
		os.Exit(1)
	}
	fmt.Println("远程调用结果:", out)
}
