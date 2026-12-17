package schema

import (
	"encoding/json"
	"errors"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/skills"
)

// Portable stop signals; adapters preserve their own error identities as well.
var (
	ErrRefusal     = errors.New("model refused response")
	ErrOutputLimit = errors.New("model output truncated")
	ErrCallBudget  = errors.New("model call budget exhausted")
	ErrToolFailure = errors.New("blocking tool failure")
)

type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// Usage 记录了单次大模型 API 调用的 Token 消耗
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`     // 输入的 Token 数量
	CompletionTokens int `json:"completion_tokens"` // 产生的 Token 数量
}

// TokenCounts preserves the distinction between an omitted counter and an explicit zero.
type TokenCounts struct {
	Input  *int `json:"prompt_tokens,omitempty"`
	Output *int `json:"completion_tokens,omitempty"`
}

type Message struct {
	// Provider evidence is local, never serialized as part of a model request.
	Observed    *TokenCounts `json:"-"`
	Stop        string       `json:"-"`
	CachedInput *int         `json:"-"`
	CacheWrite  *int         `json:"-"`
	Role        Role         `json:"role"`
	Content     string       `json:"content"`
	ToolCalls   []ToolCall   `json:"tool_calls,omitempty"`
	ToolCallID  string       `json:"tool_call_id,omitempty"`
	// 【新增】如果这是大模型 (Assistant) 的回复，此字段存放本次调用的 Token 消耗
	Usage *Usage `json:"usage,omitempty"`
}

type ToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// ImageReceipt identifies provider output; it does not grant read access.
type ImageReceipt struct {
	ID     string `json:"id"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Bytes  int    `json:"bytes"`
}

type ToolResult struct {
	Image         *ImageReceipt    `json:"-"`
	ArtifactRef   string           `json:"-"` // Only the trusted output sink supplies this ACK.
	EffectUnknown *bool            `json:"-"` // Dispatch evidence on failure; nil means no evidence.
	Skills        []skills.Binding `json:"skills,omitempty"`
	ToolCallID    string           `json:"tool_call_id"`
	Output        string           `json:"output"`
	IsError       bool             `json:"is_error"`
	ErrorKind     errkind.Kind     `json:"error_kind,omitempty"`
}

type ToolDefinition struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	InputSchema interface{} `json:"input_schema"`
}
