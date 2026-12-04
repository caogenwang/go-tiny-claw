// Package mcp 实现 Model Context Protocol 的 stdio transport 客户端。
//
// 协议：每条消息是一行 JSON-RPC 2.0，通过子进程的 stdin/stdout 传输。
// 参考规范：https://spec.modelcontextprotocol.io/specification/
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
)

// rpcRequest 是 JSON-RPC 2.0 请求。
type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// rpcResponse 是 JSON-RPC 2.0 响应（结果或错误二选一）。
type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("MCP RPC error %d: %s", e.Code, e.Message)
}

// ToolInfo 描述 MCP server 暴露的一个工具。
type ToolInfo struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description"`
	InputSchema map[string]interface{} `json:"inputSchema"`
}

// CallResult 是 tools/call 的响应。
type CallResult struct {
	Content []ContentItem `json:"content"`
	IsError bool          `json:"isError"`
}

// ContentItem 是 MCP 响应内容项（文本或其他类型）。
type ContentItem struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// Client 是一个 MCP stdio 客户端，管理单个子进程的生命周期。
type Client struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Scanner

	mu      sync.Mutex
	pending map[int64]chan rpcResponse
	nextID  atomic.Int64

	done chan struct{}
}

// readLoop 持续读取子进程 stdout，把响应分发给等待的调用方。
func (c *Client) readLoop() {
	defer close(c.done)
	for c.stdout.Scan() {
		line := c.stdout.Bytes()
		var resp rpcResponse
		if err := json.Unmarshal(line, &resp); err != nil {
			continue
		}
		c.mu.Lock()
		ch, ok := c.pending[resp.ID]
		if ok {
			delete(c.pending, resp.ID)
		}
		c.mu.Unlock()
		if ok {
			ch <- resp
		}
	}
}

// call 发送一次 JSON-RPC 请求并等待响应，超时由 ctx 控制。
func (c *Client) call(ctx context.Context, method string, params interface{}) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	req := rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: raw}
	line, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}

	ch := make(chan rpcResponse, 1)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()

	line = append(line, '\n')
	c.mu.Lock()
	_, writeErr := c.stdin.Write(line)
	c.mu.Unlock()
	if writeErr != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, fmt.Errorf("写入 MCP server: %w", writeErr)
	}

	select {
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, ctx.Err()
	case <-c.done:
		return nil, errkind.Errorf(errkind.Network, "MCP server 已退出")
	case resp := <-ch:
		if resp.Error != nil {
			return nil, resp.Error
		}
		return resp.Result, nil
	}
}

// initialize 发送 MCP initialize 握手请求，兼容 MCP 2024-11-05 协议版本。
func (c *Client) initialize(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	params := map[string]interface{}{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]interface{}{},
		"clientInfo": map[string]interface{}{
			"name":    "go-tiny-claw",
			"version": "0.1.0",
		},
	}
	if _, err := c.call(ctx, "initialize", params); err != nil {
		return err
	}
	// initialized 通知：无 ID，直接写
	notif, _ := json.Marshal(map[string]interface{}{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	})
	notif = append(notif, '\n')
	c.mu.Lock()
	_, err := c.stdin.Write(notif)
	c.mu.Unlock()
	return err
}

// ListTools 获取 MCP server 暴露的所有工具。
func (c *Client) ListTools(ctx context.Context) ([]ToolInfo, error) {
	result, err := c.call(ctx, "tools/list", map[string]interface{}{})
	if err != nil {
		return nil, fmt.Errorf("tools/list 失败: %w", err)
	}
	var resp struct {
		Tools []ToolInfo `json:"tools"`
	}
	if err := json.Unmarshal(result, &resp); err != nil {
		return nil, fmt.Errorf("解析 tools/list 响应: %w", err)
	}
	return resp.Tools, nil
}

// CallTool 调用 MCP server 上的指定工具。
func (c *Client) CallTool(ctx context.Context, name string, arguments map[string]interface{}) (*CallResult, error) {
	params := map[string]interface{}{
		"name":      name,
		"arguments": arguments,
	}
	result, err := c.call(ctx, "tools/call", params)
	if err != nil {
		return nil, fmt.Errorf("tools/call %q 失败: %w", name, err)
	}
	var cr CallResult
	if err := json.Unmarshal(result, &cr); err != nil {
		return nil, fmt.Errorf("解析 tools/call 响应: %w", err)
	}
	return &cr, nil
}

// Close 关闭与 MCP server 的连接并等待子进程退出。
func (c *Client) Close() error {
	_ = c.stdin.Close()
	select {
	case <-c.done:
	case <-time.After(3 * time.Second):
		_ = c.cmd.Process.Kill()
	}
	return c.cmd.Wait()
}

// startFromCmd wires up stdin/stdout pipes on a pre-configured Cmd, starts it,
// and runs the initialize handshake. Callers (including tests) build the Cmd
// themselves so they can set Env, Dir, or other fields before calling this.
func startFromCmd(ctx context.Context, cmd *exec.Cmd) (*Client, error) {
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("MCP stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("MCP stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("MCP server 启动失败: %w", err)
	}
	c := &Client{
		cmd:     cmd,
		stdin:   stdin,
		stdout:  bufio.NewScanner(stdout),
		pending: make(map[int64]chan rpcResponse),
		done:    make(chan struct{}),
	}
	go c.readLoop()
	if err := c.initialize(ctx); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("MCP initialize 握手失败: %w", err)
	}
	return c, nil
}

// Start 启动 MCP server 子进程并完成 initialize 握手。
// command 是可执行文件路径，args 是其参数（如 ["--stdio"]）。
func Start(ctx context.Context, command string, args ...string) (*Client, error) {
	return startFromCmd(ctx, exec.CommandContext(ctx, command, args...))
}
