// Package mcp 把知识库能力暴露成标准 MCP 工具，供外部 Agent（WorkBuddy/Qoder/自研）调用。
// 传输用 Streamable HTTP，可跨机器；工具层只依赖 pipeline，不重复实现业务逻辑。
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"companykb/internal/pipeline"
)

// NewServer 构造 MCP Server，注册知识库检索工具。
func NewServer(p *pipeline.Pipeline) *server.MCPServer {
	s := server.NewMCPServer(
		"company-kb", "1.0.0",
		server.WithToolCapabilities(true),
	)

	searchTool := mcp.NewTool("kb_search",
		mcp.WithDescription("在企业知识库中检索并回答的问题。适用于员工手册、财务报销、产品手册、API 文档等内部知识。"),
		mcp.WithString("query", mcp.Required(), mcp.Description("要查询的问题，例如：一线城市出差住宿标准是多少？")),
	)
	s.AddTool(searchTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		query, err := req.RequireString("query")
		if err != nil {
			return mcp.NewToolResultError("缺少 query 参数"), nil
		}
		ans, err := p.Answer(ctx, query, "mcp")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		out := map[string]interface{}{
			"answer": ans.Text, "refused": ans.Refused, "citations": ans.Citations,
			"trace_id": ans.TraceID,
		}
		b, _ := json.MarshalIndent(out, "", "  ")
		return mcp.NewToolResultText(string(b)), nil
	})

	// 第二个工具：纯检索（不给 LLM 生成），供调用方自己组装 prompt
	listTool := mcp.NewTool("kb_retrieve",
		mcp.WithDescription("只返回检索到的原文片段与来源，不做答案生成。适合需要自己控制生成的调用方。"),
		mcp.WithString("query", mcp.Required(), mcp.Description("检索关键词")),
		mcp.WithNumber("top_k", mcp.Description("返回条数，默认5")),
	)
	s.AddTool(listTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		query, err := req.RequireString("query")
		if err != nil {
			return mcp.NewToolResultError("缺少 query 参数"), nil
		}
		topK := req.GetFloat("top_k", 5)
		hits, err := p.Retriever.Retrieve(ctx, query, int(topK))
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		b, _ := json.MarshalIndent(hits, "", "  ")
		return mcp.NewToolResultText(string(b)), nil
	})
	return s
}

// Serve 以 Streamable HTTP 启动，监听 addr，端点为 /mcp。
func Serve(p *pipeline.Pipeline, addr, endpoint string) error {
	if endpoint == "" {
		endpoint = "/mcp"
	}
	s := NewServer(p)
	httpServer := server.NewStreamableHTTPServer(s, server.WithEndpointPath(endpoint))
	fmt.Fprintf(os.Stderr, "MCP Server 已启动: http://%s%s\n", addr, endpoint)
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           httpServer,
		ReadHeaderTimeout: 10 * time.Second,
	}
	return httpSrv.ListenAndServe()
}
