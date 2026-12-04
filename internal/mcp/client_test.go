package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

// TestMain 兼做 fake MCP server：当环境变量 MCP_FAKE_SERVER=1 时，
// 本进程作为 MCP stdio server 运行（由测试子进程通过 Start() 拉起）；
// 否则正常跑测试。
func TestMain(m *testing.M) {
	if os.Getenv("MCP_FAKE_SERVER") == "1" {
		runFakeServer()
		return
	}
	os.Exit(m.Run())
}

// runFakeServer 实现最小 MCP 服务：响应 initialize、tools/list、tools/call。
func runFakeServer() {
	scanner := bufio.NewScanner(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	for scanner.Scan() {
		var req rpcRequest
		if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
			continue
		}
		// initialized 通知没有 ID，忽略。
		if req.Method == "notifications/initialized" {
			continue
		}
		switch req.Method {
		case "initialize":
			enc.Encode(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]interface{}{
					"protocolVersion": "2024-11-05",
					"capabilities":    map[string]interface{}{},
					"serverInfo":      map[string]interface{}{"name": "fake-mcp", "version": "0.0.1"},
				},
			})
		case "tools/list":
			enc.Encode(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]interface{}{
					"tools": []map[string]interface{}{
						{
							"name":        "echo",
							"description": "回显输入文本",
							"inputSchema": map[string]interface{}{
								"type": "object",
								"properties": map[string]interface{}{
									"text": map[string]interface{}{"type": "string"},
								},
								"required": []string{"text"},
							},
						},
						{
							"name":        "fail_tool",
							"description": "总是返回错误",
							"inputSchema": map[string]interface{}{"type": "object"},
						},
					},
				},
			})
		case "tools/call":
			var params struct {
				Name      string                 `json:"name"`
				Arguments map[string]interface{} `json:"arguments"`
			}
			json.Unmarshal(req.Params, &params)
			switch params.Name {
			case "echo":
				text, _ := params.Arguments["text"].(string)
				enc.Encode(map[string]interface{}{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]interface{}{
						"content": []map[string]interface{}{
							{"type": "text", "text": text},
						},
						"isError": false,
					},
				})
			case "fail_tool":
				enc.Encode(map[string]interface{}{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]interface{}{
						"content": []map[string]interface{}{
							{"type": "text", "text": "tool error"},
						},
						"isError": true,
					},
				})
			default:
				enc.Encode(map[string]interface{}{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"error":   map[string]interface{}{"code": -32601, "message": "tool not found"},
				})
			}
		default:
			enc.Encode(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error":   map[string]interface{}{"code": -32601, "message": "method not found"},
			})
		}
	}
}

// selfExe 返回当前测试二进制的路径，用于 re-exec 成 fake server。
func selfExe(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	return exe
}

// startFakeServer 用 re-exec 模式启动 fake MCP server，返回已握手的 Client。
func startFakeServer(t *testing.T) *Client {
	t.Helper()
	ctx := context.Background()
	cmd := exec.CommandContext(ctx, selfExe(t))
	cmd.Env = append(os.Environ(), "MCP_FAKE_SERVER=1")
	c, err := startFromCmd(ctx, cmd)
	if err != nil {
		t.Fatalf("启动 fake MCP server: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// TestHandshake 验证 initialize 握手成功（startFakeServer 内部完成握手，不报错即通过）。
func TestHandshake(t *testing.T) {
	_ = startFakeServer(t)
}

// TestListTools 验证 tools/list 返回 echo 和 fail_tool 两个工具。
func TestListTools(t *testing.T) {
	c := startFakeServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	tools, err := c.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(tools) != 2 {
		t.Fatalf("期望 2 个工具，得到 %d", len(tools))
	}
	names := make(map[string]bool)
	for _, ti := range tools {
		names[ti.Name] = true
	}
	if !names["echo"] || !names["fail_tool"] {
		t.Fatalf("工具列表不符合预期: %v", names)
	}
}

// TestCallToolEcho 验证 echo 工具将输入文本回传。
func TestCallToolEcho(t *testing.T) {
	c := startFakeServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result, err := c.CallTool(ctx, "echo", map[string]interface{}{"text": "hello MCP"})
	if err != nil {
		t.Fatalf("CallTool echo: %v", err)
	}
	if result.IsError {
		t.Fatal("echo 不应返回 isError=true")
	}
	if len(result.Content) == 0 || result.Content[0].Text != "hello MCP" {
		t.Fatalf("echo 响应不符: %+v", result.Content)
	}
}

// TestCallToolFailTool 验证 fail_tool 返回 isError=true。
func TestCallToolFailTool(t *testing.T) {
	c := startFakeServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result, err := c.CallTool(ctx, "fail_tool", map[string]interface{}{})
	if err != nil {
		t.Fatalf("CallTool fail_tool: %v", err)
	}
	if !result.IsError {
		t.Fatal("fail_tool 应返回 isError=true")
	}
	if len(result.Content) == 0 || result.Content[0].Text != "tool error" {
		t.Fatalf("fail_tool 响应文本不符: %+v", result.Content)
	}
}

// TestCallToolUnknown 验证调用不存在的工具返回 RPC error（非 isError，而是协议级错误）。
func TestCallToolUnknown(t *testing.T) {
	c := startFakeServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := c.CallTool(ctx, "no_such_tool", map[string]interface{}{})
	if err == nil {
		t.Fatal("调用不存在工具应返回错误")
	}
	if !strings.Contains(err.Error(), "tool not found") {
		t.Fatalf("错误消息不符预期: %v", err)
	}
}

// mockRegistry 是最小化的工具注册表，仅记录注册了哪些工具名。
type mockRegistry struct {
	names []string
}

func (r *mockRegistry) Register(bt tools.BaseTool) {
	r.names = append(r.names, bt.Name())
}

// TestRegisterAll 验证 RegisterAll 把 echo 和 fail_tool 注册进 registry。
func TestRegisterAll(t *testing.T) {
	c := startFakeServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	reg := &mockRegistry{}
	n, err := RegisterAll(ctx, c, reg, 0)
	if err != nil {
		t.Fatalf("RegisterAll: %v", err)
	}
	if n != 2 {
		t.Fatalf("期望注册 2 个工具，得到 %d", n)
	}
	nameSet := make(map[string]bool)
	for _, name := range reg.names {
		nameSet[name] = true
	}
	if !nameSet["mcp__echo"] || !nameSet["mcp__fail_tool"] {
		t.Fatalf("注册工具集不符: %v", reg.names)
	}
}

// TestToolExecuteEcho 通过 Tool.Execute 验证 echo 工具端到端路径。
func TestToolExecuteEcho(t *testing.T) {
	c := startFakeServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	tools, err := c.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var echoInfo ToolInfo
	for _, ti := range tools {
		if ti.Name == "echo" {
			echoInfo = ti
			break
		}
	}
	tool := NewTool(c, echoInfo, 5*time.Second)

	args, _ := json.Marshal(map[string]interface{}{"text": "world"})
	out, err := tool.Execute(ctx, args)
	if err != nil {
		t.Fatalf("Tool.Execute echo: %v", err)
	}
	if out != "world" {
		t.Fatalf("期望输出 'world'，得到 %q", out)
	}
}

// TestToolExecuteFailTool 通过 Tool.Execute 验证 fail_tool 返回 errkind 包装的错误。
func TestToolExecuteFailTool(t *testing.T) {
	c := startFakeServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	tools, err := c.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var failInfo ToolInfo
	for _, ti := range tools {
		if ti.Name == "fail_tool" {
			failInfo = ti
			break
		}
	}
	tool := NewTool(c, failInfo, 5*time.Second)

	args, _ := json.Marshal(map[string]interface{}{})
	_, err = tool.Execute(ctx, args)
	if err == nil {
		t.Fatal("fail_tool Execute 应返回错误")
	}
	if !strings.Contains(err.Error(), "tool error") {
		t.Fatalf("错误消息不含 'tool error': %v", err)
	}
}

// suppress unused import warnings for fmt and time if needed
var _ = fmt.Sprintf
