// Package ping 提供 MCP 连接测试工具。
package ping

import (
	"context"

	"github.com/juanjiTech/jframe/mod/mcp/handler"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type Input struct{}

type Output struct {
	Ping string `json:"ping" jsonschema:"连接状态说明"`
	User string `json:"user" jsonschema:"当前调用者用户名（Authorization token 对应）"`
}

func Greeting(ctx context.Context, _ *mcp.CallToolRequest, _ Input) (*mcp.CallToolResult, Output, error) {
	user := handler.User(ctx)
	if user == "" {
		user = handler.Unknown
	}
	return nil, Output{
		Ping: "MCP connected successfully, service is sec-risk-mcp, user is " + user,
		User: user,
	}, nil
}
