// Package session 以只追加的事件日志记录一次任务中发生的一切。
// 消息序列、指标与回放都从这里派生，不在别处维护第二份状态。
package session

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/skills"
)

// FormatVersion 是事件格式的版本，写在 session/start 里。
// 第一个外部用户之前允许直接改；之后只允许新增可选事件或可选字段。
const FormatVersion = 1

// 事件类型判别式。新增类型必须同时更新 DeriveMessages，否则读取时会直接报错。
const (
	TypeSessionStart     = "session/start"
	TypeSystemPrompt     = "system/prompt"
	TypeTurnStart        = "turn/start"
	TypeUserMessage      = "user/message"
	TypeAssistantMessage = "assistant/message"
	TypeAssistantError   = "assistant/error"
	TypeToolResult       = "tool/result"
	TypePolicyDecision   = "policy/decision"
	TypeContextCompacted = "context/compacted"
	TypeTurnEnd          = "turn/end"
	TypeSessionEnd       = "session/end"
)

// turn/end 与 session/end 的终止原因。
// continue 只出现在 turn/end：这一轮请求了工具，循环继续。
// session/end 只用另外四个终止值，它们才回答「任务为什么结束」。
const (
	ReasonContinue     = "continue"
	ReasonModelStopped = "model_stopped"
	ReasonMaxTurns     = "max_turns"
	ReasonError        = "error"
	ReasonBudget       = "budget"
)

// validTurnReason 判断 r 能否作为 turn/end 的原因：注意它多一个 continue。
func validTurnReason(r string) bool {
	return r == ReasonContinue || validSessionReason(r)
}

// validSessionReason 判断 r 能否作为 session/end 的原因：只有四个终止值。
// continue 不是终止原因——「这一轮还要继续」不能回答「任务为什么结束」。
func validSessionReason(r string) bool {
	switch r {
	case ReasonModelStopped, ReasonMaxTurns, ReasonError, ReasonBudget:
		return true
	default:
		return false
	}
}

// 模型调用的两个阶段。两段都到达下一次请求，因此都要记事件。
const (
	PhaseThinking = "thinking"
	PhaseAction   = "action"
)

// Event 是日志中的一条记录。Seq 从 1 开始连续不跳号，
// 这个性质是崩溃恢复的判据：读到第 N 条后被杀，重读必须得到 1..N。
type Event struct {
	Seq  int64           `json:"seq"`
	Type string          `json:"type"`
	TS   time.Time       `json:"ts"`
	Data json.RawMessage `json:"data"`
}

// Decode 把事件的 Data 解析到 v。
func (e Event) Decode(v any) error {
	if err := json.Unmarshal(e.Data, v); err != nil {
		return fmt.Errorf("解析 %s 事件失败: %w", e.Type, err)
	}
	return nil
}

// SessionStart 描述一次任务的起点。
type SessionStart struct {
	ID            string `json:"id"`
	WorkDir       string `json:"workdir"`
	Model         string `json:"model"`
	FormatVersion int    `json:"format_version"`
}

// SystemPrompt 是拼好的系统提示。系统提示同样到达模型，因此必须可重建；
// 只在内容变化时写一次，重放时取最后一条。
type SystemPrompt struct {
	Content string `json:"content"`
	Hash    string `json:"hash"`
}

// TurnStart records a run boundary independently of system prompt deduplication.
type TurnStart struct {
	Config   *RunConfig       `json:"config,omitempty"`
	RunID    string           `json:"run_id,omitempty"`
	RunStart bool             `json:"run_start,omitempty"`
	Skills   []skills.Binding `json:"skills,omitempty"`
	Turn     int              `json:"turn"`
}

// UserMessage 是进入模型的外部输入。
type UserMessage struct {
	Content string `json:"content"`
}

// Call 是一次工具调用。它只出现在 assistant/message 里，不单独成事件。
type Call struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// AssistantMessage 是模型的一次回复，可能带工具调用。
// Phase 区分思考与行动：两段都进入了下一轮请求，只记一段就重建不出当时的输入。
// Usage 是该次调用的用量，指标从这里派生，不另存计数器。
type AssistantMessage struct {
	Models    []ModelObservation `json:"models,omitempty"`
	Phase     string             `json:"phase"`
	Content   string             `json:"content"`
	ToolCalls []Call             `json:"tool_calls,omitempty"`
	Usage     *Usage             `json:"usage,omitempty"`
}

// AssistantError 记录一次失败的模型调用。失败不是回复，因此独立成事件。
type AssistantError struct {
	Models    []ModelObservation `json:"models,omitempty"`
	Turn      int                `json:"turn"`
	Phase     string             `json:"phase"` // thinking | action
	ErrorKind errkind.Kind       `json:"error_kind"`
	Error     string             `json:"error"`
}

// ToolResult 是单次工具执行的结论，自带 name 以便单独统计。
type ToolResult struct {
	Image       *schema.ImageReceipt `json:"image,omitempty"`
	ArtifactRef string               `json:"artifact_ref,omitempty"`
	Observation *ToolObservation     `json:"observation,omitempty"`
	Skills      []skills.Binding     `json:"skills,omitempty"`
	CallID      string               `json:"call_id"`
	Name        string               `json:"name"`
	Output      string               `json:"output"`
	IsError     bool                 `json:"is_error"`
	ErrorKind   errkind.Kind         `json:"error_kind"`
	DurationMS  int64                `json:"duration_ms"`
}

// PolicyDecision 记录一次策略判定，仅用于投影。
// 被拒绝时仍会写一条 tool/result，拒绝理由通过它回到模型。
type PolicyDecision struct {
	CallID   string `json:"call_id"`
	Decision string `json:"decision"` // allow | deny | ask
	Reason   string `json:"reason"`
}

// ContextCompacted 记录一次上下文压缩。Dropped 是被丢弃事件的 seq，
// 重放时按它跳过，从而得到与当时一致的消息序列。
// Summary 是可选的摘要正文：被丢弃内容的浓缩版，重放时作为一条消息注入模型输入，
// 因此它同样是模型可见内容，必须可重建（I1）。为空表示纯丢弃——摘要调用失败、
// 或摘要不比它替代的内容短，都会降级成不带 Summary 的压缩。
type ContextCompacted struct {
	Model        *ModelObservation `json:"model,omitempty"`
	BeforeTokens int               `json:"before_tokens"`
	AfterTokens  int               `json:"after_tokens"`
	Dropped      []int64           `json:"dropped"`
	Summary      string            `json:"summary,omitempty"`
}

// TurnEnd 标记一轮的结束及原因。历史被裁剪时可从 Checkpoint 恢复参考信息。
type TurnEnd struct {
	Verification *Verification   `json:"verification,omitempty"`
	Turn         int             `json:"turn"`
	Reason       string          `json:"reason"`
	Checkpoint   *TaskCheckpoint `json:"checkpoint,omitempty"`
}

// Usage 是一次会话的累计用量。
// 不存金额：单价会变，价格表是派生指标的计算参数，不是发生过的事实。
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

// SessionEnd 标记会话结束及原因，仅用于投影。
type SessionEnd struct {
	Run    *RunOutcome `json:"run,omitempty"`
	Reason string      `json:"reason"`
	Usage  Usage       `json:"usage"`
}
