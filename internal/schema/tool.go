package schema

import "time"

// SideEffect 描述工具调用的副作用类型，用于权限控制和审计。
type SideEffect string

const (
	// SideEffectNone 表示无副作用（如纯计算、格式转换）
	SideEffectNone SideEffect = "none"

	// SideEffectRead 表示读取文件系统或外部资源
	SideEffectRead SideEffect = "read"

	// SideEffectWrite 表示修改文件系统
	SideEffectWrite SideEffect = "write"

	// SideEffectExec 表示执行命令，可能有任意副作用
	SideEffectExec SideEffect = "exec"
)

// ToolMeta 定义工具的元属性，用于调度、安全控制和监控。
type ToolMeta struct {
	// SideEffect 副作用类型，策略层据此判定是否需要审批
	SideEffect SideEffect

	// Timeout 执行超时时间，0 表示使用默认值
	Timeout time.Duration

	// Idempotent 是否幂等。幂等工具可以安全重试，非幂等工具需要更谨慎的错误处理
	Idempotent bool
}
