package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

// Tool 把 MCP server 暴露的一个工具包装成 tools.BaseTool，可直接注册进 tools.Registry。
type Tool struct {
	client  *Client
	info    ToolInfo
	timeout time.Duration
	prefix  string // 注册名前缀，如 "mcp__"，避免与本地工具重名
}

// NewTool 构造一个 MCP 工具适配器。timeout 是单次调用上限；0 表示使用默认值 30s。
// prefix 是工具注册名前缀（如 "mcp__"）；传空串则使用原名（向后兼容）。
func NewTool(client *Client, info ToolInfo, timeout time.Duration) *Tool {
	return newTool(client, info, timeout, "mcp__")
}

// newTool 是带 prefix 参数的内部构造函数，供 RegisterAll 和测试使用。
func newTool(client *Client, info ToolInfo, timeout time.Duration, prefix string) *Tool {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &Tool{client: client, info: info, timeout: timeout, prefix: prefix}
}

func (t *Tool) Name() string { return t.prefix + t.info.Name }

func (t *Tool) Spec() tools.ToolSpec {
	// MCP 工具默认视为有副作用（write 级）：比全放行更保守，接入方可覆盖。
	return tools.ToolSpec{SideEffect: true}
}

func (t *Tool) Meta() schema.ToolMeta {
	return schema.ToolMeta{
		SideEffect: schema.SideEffectWrite,
		Timeout:    t.timeout,
		Idempotent: false,
	}
}

func (t *Tool) Definition() schema.ToolDefinition {
	inputSchema := t.info.InputSchema
	if inputSchema == nil {
		inputSchema = map[string]interface{}{"type": "object", "properties": map[string]interface{}{}}
	}
	return schema.ToolDefinition{
		Name:        t.prefix + t.info.Name,
		Description: t.info.Description,
		InputSchema: inputSchema,
	}
}

func (t *Tool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	var arguments map[string]interface{}
	if len(args) > 0 && string(args) != "null" {
		if err := json.Unmarshal(args, &arguments); err != nil {
			return "", errkind.Wrap(errkind.InvalidArgs, fmt.Errorf("MCP 参数解析失败: %w", err))
		}
	}
	if arguments == nil {
		arguments = map[string]interface{}{}
	}

	ctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()

	result, err := t.client.CallTool(ctx, t.info.Name, arguments)
	if err != nil {
		if ctx.Err() != nil {
			return "", errkind.Errorf(errkind.Timeout, "MCP 工具 %q 超时", t.info.Name)
		}
		return "", errkind.Wrap(errkind.Internal, err)
	}

	// 把 content 数组拼成一条文本输出。
	var parts []string
	for _, item := range result.Content {
		if item.Type == "text" && item.Text != "" {
			parts = append(parts, item.Text)
		}
	}
	out := strings.Join(parts, "\n")
	if result.IsError {
		return "", errkind.Errorf(errkind.Internal, "MCP 工具 %q 返回错误: %s", t.info.Name, out)
	}
	return out, nil
}

// RegisterAll 从 MCP server 拉取工具列表，把每个工具注册进 registry。
// timeout 是每个工具单次调用的上限，传 0 使用默认值 30s。
// 所有工具名自动加 "mcp__" 前缀，避免与本地同名工具冲突。
// 注册失败不中断：返回成功注册的工具数量和最后一个错误。
func RegisterAll(ctx context.Context, client *Client, registry interface {
	Register(tools.BaseTool)
}, timeout time.Duration) (int, error) {
	toolList, err := client.ListTools(ctx)
	if err != nil {
		return 0, fmt.Errorf("获取 MCP 工具列表失败: %w", err)
	}
	for _, info := range toolList {
		registry.Register(newTool(client, info, timeout, "mcp__"))
	}
	return len(toolList), nil
}
