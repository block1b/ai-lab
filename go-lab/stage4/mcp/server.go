// MCP Server：把 stage4 的财报工具暴露成标准 MCP 服务。
// 传输层用 Streamable HTTP（MCP 2025-03-26 推荐协议），可跨机器访问；
// stdio 只能本机父子进程通信，教学上补 HTTP 版才看得到"远程工具"的真实形态。
//
// 运行：go run ./stage4/mcp --addr 127.0.0.1:18080
// 客户端：go run ./stage4/mcpcheck --url http://127.0.0.1:18080/mcp
//
// 默认只绑 127.0.0.1。要局域网/容器访问，改成 0.0.0.0 并自行加鉴权/防火墙。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"os"

	"github.com/cloudwego/eino/components/tool"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"golab/stage4/tools"
)

// toolMap 启动时构建一次、全程复用。老版本在 callTool 里每次 BuildTools()，
// 每次工具调用都重建 4 个 InferTool 对象，纯浪费。
var toolMap map[string]tool.InvokableTool

func main() {
	addr := flag.String("addr", "127.0.0.1:18080", "HTTP 监听地址")
	path := flag.String("path", "/mcp", "MCP 端点路径")
	flag.Parse()

	ctx := context.Background()
	built, err := tools.BuildTools()
	if err != nil {
		log.Fatalf("构建工具失败: %v", err)
	}
	toolMap = make(map[string]tool.InvokableTool, len(built))
	for _, t := range built {
		info, err := t.Info(ctx)
		if err != nil {
			log.Fatalf("读取工具信息失败: %v", err)
		}
		toolMap[info.Name] = t
	}

	s := server.NewMCPServer("finance-report-tools", "1.0.0",
		server.WithToolCapabilities(true))

	s.AddTool(mcp.NewTool("calculate",
		mcp.WithDescription("安全算术计算器，支持 + - * / %，拒绝非算术字符"),
		mcp.WithString("expression", mcp.Description("算术表达式"), mcp.Required()),
	), calcHandler)

	s.AddTool(mcp.NewTool("growth_rate",
		mcp.WithDescription("计算增长率百分比"),
		mcp.WithNumber("current", mcp.Description("本期数值"), mcp.Required()),
		mcp.WithNumber("previous", mcp.Description("上期数值"), mcp.Required()),
	), growthHandler)

	s.AddTool(mcp.NewTool("get_metric",
		mcp.WithDescription("查询财报结构化指标"),
		mcp.WithNumber("year", mcp.Description("年份"), mcp.Required()),
		mcp.WithString("metric", mcp.Description("指标名"), mcp.Required()),
	), metricHandler)

	s.AddTool(mcp.NewTool("rag_search",
		mcp.WithDescription("检索财报文本段落"),
		mcp.WithString("query", mcp.Description("检索关键词"), mcp.Required()),
	), searchHandler)

	httpServer := server.NewStreamableHTTPServer(s, server.WithEndpointPath(*path))
	log.SetOutput(os.Stderr)
	log.Printf("finance-report-tools MCP 启动，工具数 %d，transport=streamable-http，端点 http://%s%s",
		len(toolMap), *addr, *path)
	if err := httpServer.Start(*addr); err != nil {
		log.Fatalf("server error: %v", err)
	}
}

// callTool 把 MCP 参数转成 JSON，调本地 Eino 工具。
// 注意方向：这里是"本地工具 → MCP 暴露"，client 那边才是"MCP 工具 → Agent 可用工具"。
func callTool(ctx context.Context, name string, args map[string]any) (*mcp.CallToolResult, error) {
	t, ok := toolMap[name]
	if !ok {
		return mcp.NewToolResultError("未知工具: " + name), nil
	}
	b, err := json.Marshal(args)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	out, err := t.InvokableRun(ctx, string(b))
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return mcp.NewToolResultText(out), nil
}

func calcHandler(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	a := req.GetArguments()
	return callTool(ctx, "calculate", map[string]any{"expression": a["expression"]})
}

func growthHandler(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	a := req.GetArguments()
	return callTool(ctx, "growth_rate", map[string]any{"current": a["current"], "previous": a["previous"]})
}

func metricHandler(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	a := req.GetArguments()
	return callTool(ctx, "get_metric", map[string]any{"year": a["year"], "metric": a["metric"]})
}

func searchHandler(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	a := req.GetArguments()
	return callTool(ctx, "rag_search", map[string]any{"query": a["query"]})
}
