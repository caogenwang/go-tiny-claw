// Package errkind 定义失败分类的闭集，以及携带分类的错误。
//
// 闭集的意义：调用方可以按类别决定重试、退回模型还是终止，而不必匹配错误文本。
// 新增取值必须同时更新 docs/00-design-constraints.md §2.4 与本文件的 Valid，
// 不允许在业务代码里临时拼接字符串。
package errkind

import (
	"errors"
	"fmt"
	"io/fs"
)

// Kind 是一类失败。
type Kind string

// 闭集的全部取值，含义见 docs/00-design-constraints.md §2.4。
const (
	// InvalidArgs 表示模型给的参数没通过校验，允许改参数重试。
	InvalidArgs Kind = "invalid_args"
	// NotFound 表示目标路径或资源不存在，回给模型。
	NotFound Kind = "not_found"
	// Denied 表示策略或安全校验拒绝（含越权、重复调用），不重试同一参数。
	Denied Kind = "denied"
	// Timeout 表示超时，允许有限重试。
	Timeout Kind = "timeout"
	// Canceled 表示被调用方主动终止（Ctrl-C、预算闸），不得重试。
	Canceled Kind = "canceled"
	// ExitCode 表示命令非零退出，回给模型并附 stderr。
	ExitCode Kind = "exit_code"
	// Conflict 表示并发冲突或多处匹配，提示加上下文或重新读取。
	Conflict Kind = "conflict"
	// RateLimit 表示限流，退避重试。
	RateLimit Kind = "rate_limit"
	// Auth 表示凭证无效，立即终止不重试。
	Auth Kind = "auth"
	// ContextOverflow 表示超出上下文窗口，压缩后重试一次。
	ContextOverflow Kind = "context_overflow"
	// Network 表示连接失败或服务端错误，有限重试。
	Network Kind = "network"
	// Internal 表示不应发生的 harness bug，终止并报出，不重试。
	Internal Kind = "internal"
)

// Valid 判断 k 是否属于闭集。
func (k Kind) Valid() bool {
	switch k {
	case InvalidArgs, NotFound, Denied, Timeout, Canceled, ExitCode,
		Conflict, RateLimit, Auth, ContextOverflow, Network, Internal:
		return true
	default:
		return false
	}
}

// String 返回类别的字面值，便于日志与事件直接使用。
func (k Kind) String() string { return string(k) }

// Error 是带分类的错误。分类与原始错误分开存放：
// 分类决定怎么处理，原始错误决定怎么向人解释。
type Error struct {
	Kind Kind
	Err  error
}

// Error 实现 error。
func (e *Error) Error() string { return e.Err.Error() }

// Unwrap 让 errors.Is / errors.As 能穿透到原始错误。
func (e *Error) Unwrap() error { return e.Err }

// Errorf 构造一个带分类的错误。
func Errorf(k Kind, format string, args ...any) error {
	return &Error{Kind: k, Err: fmt.Errorf(format, args...)}
}

// Wrap 给已有错误贴上分类；err 为 nil 时返回 nil。
func Wrap(k Kind, err error) error {
	if err == nil {
		return nil
	}
	return &Error{Kind: k, Err: err}
}

// Of 返回错误的分类。未携带分类的错误一律视为 Internal：
// 「不该失败的东西失败了」必须与预期内的失败可区分。
func Of(err error) Kind {
	if err == nil {
		return ""
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return Internal
}

// KindFS 把文件系统错误归类：不存在与无权限是最常见的两种模型可自行纠正的失败。
func KindFS(err error) Kind {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return NotFound
	case errors.Is(err, fs.ErrPermission):
		return Denied
	default:
		return Internal
	}
}

// FromFS 给文件系统错误贴上分类。
func FromFS(err error) error {
	if err == nil {
		return nil
	}
	return Wrap(KindFS(err), err)
}
