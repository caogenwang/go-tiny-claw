package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"log"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/observability"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

// ToolSpec 是工具的调度与安全属性。
// 策略层据此判定，工具自己声明，业务不得在运行时改写。
type ToolSpec struct {
	// SideEffect 为真表示调用会改动工作区或执行命令。
	// 内核默认策略拒绝这类工具：能力必须由业务显式授予。
	SideEffect bool
}

type BaseTool interface {
	Name() string
	Definition() schema.ToolDefinition
	Spec() ToolSpec
	Execute(ctx context.Context, args json.RawMessage) (string, error)
}

// MiddlewareFunc 定义了中间件的签名。
// 它接收当前的 ToolCall，并返回一个是否允许执行的布尔值 (allowed)，以及拦截时的原因 (rejectReason)。
type MiddlewareFunc func(ctx context.Context, call schema.ToolCall) (allowed bool, rejectReason string)

type Registry interface {
	Register(tool BaseTool)
	Use(mw MiddlewareFunc) // 【新增】全局 Middleware 挂载点
	GetAvailableTools() []schema.ToolDefinition
	// Spec 返回已注册工具的属性；第二个返回值为假表示工具不存在。
	Spec(name string) (ToolSpec, bool)
	Execute(ctx context.Context, call schema.ToolCall) schema.ToolResult
}

type registryImpl struct {
	workDir     string
	tools       map[string]BaseTool
	order       []string         // 注册顺序，保证工具清单稳定（map 遍历顺序随机）
	middlewares []MiddlewareFunc // 【新增】保存挂载的中间件链
}

// NewRegistry 创建工具注册表。workDir 同时是溢写目录的根：
// 工具输出超过上限时写入 <workDir>/.claw/outputs，只回预览与路径。
func NewRegistry(workDir string) Registry {
	return &registryImpl{
		workDir:     workDir,
		tools:       make(map[string]BaseTool),
		middlewares: make([]MiddlewareFunc, 0),
	}
}

func (r *registryImpl) Use(mw MiddlewareFunc) {
	r.middlewares = append(r.middlewares, mw)
}

func (r *registryImpl) Register(tool BaseTool) {
	name := tool.Name()
	if _, exists := r.tools[name]; exists {
		log.Printf("[Warning] 工具 '%s' 已经被注册，将被覆盖。\n", name)
	} else {
		r.order = append(r.order, name)
	}
	r.tools[name] = tool
	log.Printf("[Registry] 成功挂载工具: %s\n", name)
}

// GetAvailableTools 按注册顺序返回工具定义。
// 顺序稳定才能命中供应商的提示词缓存，也才能让同一提示词重复运行时输出不抖动。
func (r *registryImpl) GetAvailableTools() []schema.ToolDefinition {
	defs := make([]schema.ToolDefinition, 0, len(r.order))
	for _, name := range r.order {
		defs = append(defs, r.tools[name].Definition())
	}
	return defs
}

// Spec 返回已注册工具的属性，供策略层判定。
func (r *registryImpl) Spec(name string) (ToolSpec, bool) {
	tool, ok := r.tools[name]
	if !ok {
		return ToolSpec{}, false
	}
	return tool.Spec(), true
}

func (r *registryImpl) Execute(ctx context.Context, call schema.ToolCall) schema.ToolResult {
	// 【埋点 5】：开启工具执行的 Span
	ctx, span := observability.StartSpan(ctx, "Tool.Execute")
	span.AddAttribute("tool_name", call.Name)
	// 将 JSON 参数存入以备调试
	span.AddAttribute("arguments", string(call.Arguments))

	defer span.EndSpan() // 无论成功失败，确保结束

	// 1. 路由查找
	tool, exists := r.tools[call.Name]
	if !exists {
		return schema.ToolResult{
			ToolCallID: call.ID,
			Output:     fmt.Sprintf("Error: 系统中不存在名为 '%s' 的工具。", call.Name),
			IsError:    true,
			ErrorKind:  errkind.InvalidArgs,
		}
	}

	// 2. 【核心防御】在执行底层逻辑前，依次运行所有的 Middleware
	for _, mw := range r.middlewares {
		allowed, reason := mw(ctx, call)
		if !allowed {
			log.Printf("[Registry] ⚠️ 工具 %s 被 Middleware 拦截: %s\n", call.Name, reason)
			span.AddAttribute("intercepted", true)
			span.AddAttribute("reject_reason", reason)
			return schema.ToolResult{
				ToolCallID: call.ID,
				Output:     fmt.Sprintf("执行被系统拦截。原因: %s", reason),
				IsError:    true, // 必须返回 Error，强制大模型阅读拒绝理由
				ErrorKind:  errkind.Denied,
			}
		}
	}

	// 3. 执行工具逻辑 (如果所有 Middleware 都放行了)
	output, err := tool.Execute(ctx, call.Arguments)

	// 我们甚至可以只截取输出的前 100 字符放入 Trace，防止 Trace 文件过度膨胀
	span.AddAttribute("output_preview", truncate(output, 100))

	if err != nil {
		span.AddAttribute("tool_error", err.Error())
		// 工具失败时仍会返回已捕获的输出（如 stderr），必须一并交给模型，
		// 否则模型只能看到"退出码非零"而不知道错在哪。
		message := err.Error()
		if output != "" {
			message = output + "\n" + message
		}
		kind := errkind.Of(err)
		if !kind.Valid() {
			kind = errkind.Internal
		}
		return schema.ToolResult{
			ToolCallID: call.ID,
			Output:     r.inline(call.Name, message),
			IsError:    true,
			ErrorKind:  kind,
		}
	}

	return schema.ToolResult{
		ToolCallID: call.ID,
		Output:     r.inline(call.Name, output),
		IsError:    false,
	}
}

// inline 让工具输出遵守模型可承受的长度上限；超限部分的全文落在工作区里，不丢。
func (r *registryImpl) inline(tool, output string) string {
	return inlineOutput(r.workDir, tool, output)
}

func truncate(s string, max int) string {
	if len(s) > max {
		return s[:max] + "..."
	}
	return s
}
