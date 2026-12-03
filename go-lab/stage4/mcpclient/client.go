// Package mcpclient 把远程 MCP 工具桥接成 Eino 工具，供 Agent / CLI 复用。
//
// 与 stage4/mcp/client.go 的关系：本包是可复用实现，那个文件是独立联调 CLI。
// 传输层用 Streamable HTTP，可跨机器；stdio 只能本机父子进程。
package mcpclient

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
)

// BridgeTool 把一个远程 MCP 工具包装成 Eino InvokableTool。
// 对 Agent 而言它和本地 InferTool 工具接口一致，差别只在 InvokableRun 走 HTTP。
type BridgeTool struct {
	cli      *client.Client
	name     string
	desc     string
	toolInfo *schema.ToolInfo
}

func (b *BridgeTool) Info(_ context.Context) (*schema.ToolInfo, error) {
	return b.toolInfo, nil
}

func (b *BridgeTool) InvokableRun(ctx context.Context, argumentsInJSON string, _ ...tool.Option) (string, error) {
	var args map[string]any
	if err := json.Unmarshal([]byte(argumentsInJSON), &args); err != nil {
		return "", fmt.Errorf("解析工具参数失败: %w", err)
	}
	req := mcp.CallToolRequest{}
	req.Params.Name = b.name
	req.Params.Arguments = args

	resp, err := b.cli.CallTool(ctx, req)
	if err != nil {
		return "", fmt.Errorf("调用远程工具 %s 失败: %w", b.name, err)
	}
	var parts []string
	for _, c := range resp.Content {
		if tc, ok := c.(mcp.TextContent); ok && tc.Text != "" {
			parts = append(parts, tc.Text)
		}
	}
	out := strings.Join(parts, "\n")
	if resp.IsError {
		return "", fmt.Errorf("远程工具 %s 返回错误: %s", b.name, out)
	}
	if out == "" {
		return "(工具返回空内容)", nil
	}
	return out, nil
}

// Connect 连远程 MCP Server，握手 + 发现工具，返回桥接工具和 client 句柄。
// 调用方必须在 Agent 全程保持 client 存活，最后 Close()。
func Connect(ctx context.Context, baseURL string) (*client.Client, []tool.InvokableTool, error) {
	c, err := client.NewStreamableHttpClient(baseURL)
	if err != nil {
		return nil, nil, fmt.Errorf("创建 MCP Client 失败: %w", err)
	}
	initReq := mcp.InitializeRequest{}
	initReq.Params.ProtocolVersion = mcp.LATEST_LEGACY_PROTOCOL_VERSION
	initReq.Params.ClientInfo = mcp.Implementation{Name: "go-lab-stage4", Version: "1.0.0"}
	if _, err := c.Initialize(ctx, initReq); err != nil {
		_ = c.Close()
		return nil, nil, fmt.Errorf("MCP 握手失败: %w", err)
	}
	listed, err := c.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		_ = c.Close()
		return nil, nil, fmt.Errorf("发现工具失败: %w", err)
	}

	bridged := make([]tool.InvokableTool, 0, len(listed.Tools))
	for _, t := range listed.Tools {
		params, err := schemaFromMCP(t.InputSchema)
		if err != nil {
			_ = c.Close()
			return nil, nil, fmt.Errorf("工具 %s 的 schema 转换失败: %w", t.Name, err)
		}
		bridged = append(bridged, &BridgeTool{
			cli:      c,
			name:     t.Name,
			desc:     t.Description,
			toolInfo: &schema.ToolInfo{Name: t.Name, Desc: t.Description, ParamsOneOf: params},
		})
	}
	return c, bridged, nil
}

// schemaFromMCP 把 MCP 的 JSON Schema 原样转成 Eino ParamsOneOf。
// 中转一次 JSON 是因为两边 schema 类型不同但都遵循同一份 JSON Schema 规范。
func schemaFromMCP(in mcp.ToolInputSchema) (*schema.ParamsOneOf, error) {
	b, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	var js jsonschema.Schema
	if err := json.Unmarshal(b, &js); err != nil {
		return nil, err
	}
	return schema.NewParamsOneOfByJSONSchema(&js), nil
}
