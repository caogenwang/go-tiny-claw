package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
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
	Meta() schema.ToolMeta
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

// OutputSink saves oversized tool output and returns a bounded single-line
// reference for the recorded tool result. It is a trusted resource hook, not a
// tool or middleware. It may be called concurrently and must join real I/O.
// Failure NEVER falls back to the default workspace writer or retries.
type OutputSink func(context.Context, string, string) (string, error)

type registryImpl struct {
	outputSink  OutputSink
	workDir     string
	tools       map[string]BaseTool
	order       []string         // 注册顺序，保证工具清单稳定（map 遍历顺序随机）
	middlewares []MiddlewareFunc // 【新增】保存挂载的中间件链
}

// NewRegistry 创建工具注册表。workDir 同时是溢写目录的根：
// 工具输出超过上限时写入 <workDir>/.claw/outputs，只回预览与路径。
func NewRegistry(workDir string) Registry {
	return NewRegistryWithOutput(workDir, nil)
}

// NewRegistryWithOutput retains the default registry behavior but replaces
// oversized output storage when sink is non-nil. Nil preserves CLI compatibility.
func NewRegistryWithOutput(workDir string, sink OutputSink) Registry {
	return &registryImpl{
		outputSink:  sink,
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
	// 1. 路由查找
	tool, exists := r.tools[call.Name]
	if !exists {
		return schema.ToolResult{
			ToolCallID:    call.ID,
			Output:        fmt.Sprintf("Error: 系统中不存在名为 '%s' 的工具。", call.Name),
			IsError:       true,
			ErrorKind:     errkind.InvalidArgs,
			EffectUnknown: new(bool),
		}
	}

	// ToolMeta.Timeout is enforced at the registry boundary. Implementations must
	// honor ctx; this boundary never detaches tool work into a goroutine.
	if timeout := tool.Meta().Timeout; timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	// 2. 【核心防御】在执行底层逻辑前，依次运行所有的 Middleware
	for _, mw := range r.middlewares {
		allowed, reason := mw(ctx, call)
		if !allowed {
			log.Printf("[Registry] ⚠️ 工具 %s 被 Middleware 拦截: %s\n", call.Name, reason)
			return schema.ToolResult{
				ToolCallID:    call.ID,
				Output:        fmt.Sprintf("执行被系统拦截。原因: %s", reason),
				IsError:       true, // 必须返回 Error，强制大模型阅读拒绝理由
				ErrorKind:     errkind.Denied,
				EffectUnknown: new(bool),
			}
		}
	}

	// 3. 执行工具逻辑 (如果所有 Middleware 都放行了)
	mayHaveEffect := tool.Spec().SideEffect
	result := schema.ToolResult{ToolCallID: call.ID}
	var output string
	var err error
	// Only this concrete loader enforces the atomic per-run body budget. A
	// third-party tool with the same name must still use the ordinary sink.
	if loader, ok := tool.(*LoadSkillTool); ok {
		load, loadErr := loader.load(ctx, call.Arguments)
		if loadErr == nil {
			err = ctx.Err()
			if err == nil {
				result.Output = load.Body
				result.Skills = load.Bindings
				return result
			}
		} else {
			err = loadErr
		}
	} else if generator, ok := tool.(*GenerateImageTool); ok {
		output, result.Image, err = generator.generate(ctx, call.Arguments)
	} else {
		output, err = tool.Execute(ctx, call.Arguments)
	}
	if err == nil {
		switch ctx.Err() {
		case context.DeadlineExceeded:
			err = errkind.Wrap(errkind.Timeout, ctx.Err())
		case context.Canceled:
			err = errkind.Wrap(errkind.Canceled, ctx.Err())
		}
	}
	if err != nil {
		// Keep captured output (e.g. stderr) along with the tool's failure.
		if output != "" {
			output += "\n"
		}
		output += err.Error()
		result.IsError = true
		result.ErrorKind = errkind.Of(err)
		if !result.ErrorKind.Valid() {
			result.ErrorKind = errkind.Internal
		}
	}
	var outputErr error
	if r.outputSink == nil {
		result.Output = inlineOutput(r.workDir, call.Name, output)
	} else {
		result.Output, result.ArtifactRef, outputErr = inlineWithSink(ctx, r.outputSink, call.Name, output)
	}
	if outputErr != nil {
		result.IsError = true
		result.ErrorKind = errkind.Internal
		switch {
		case errors.Is(outputErr, context.Canceled), errors.Is(ctx.Err(), context.Canceled):
			result.ErrorKind = errkind.Canceled
		case errors.Is(outputErr, context.DeadlineExceeded), errors.Is(ctx.Err(), context.DeadlineExceeded):
			result.ErrorKind = errkind.Timeout
		}
	}
	// An error, even Denied or a failed output ACK, cannot prove rollback
	// after a tool with side effects was dispatched.
	if result.IsError {
		result.EffectUnknown = &mayHaveEffect
	}
	return result
}
