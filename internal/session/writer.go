package session

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

// Session 是一次任务的写入句柄。
// 它不持有对话历史：需要消息时从日志派生，因此内存里不会出现第二份真相。
type Session struct {
	ID      string
	WorkDir string
	Model   string

	log *Log
}

// Start 新建会话并在文件里写下 session/start。
func Start(path, id, workDir, model string) (*Session, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("创建会话目录失败: %w", err)
	}
	l, err := Create(path)
	if err != nil {
		return nil, err
	}
	s := &Session{ID: id, WorkDir: workDir, Model: model, log: l}
	if err := s.append(TypeSessionStart, SessionStart{
		ID:            id,
		WorkDir:       workDir,
		Model:         model,
		FormatVersion: FormatVersion,
	}); err != nil {
		l.Close()
		return nil, err
	}
	return s, nil
}

// Resume 打开已有会话，保留此前写下的全部事件。
func Resume(path string) (*Session, error) {
	events, err := Read(path)
	if err != nil {
		return nil, err
	}
	if len(events) == 0 || events[0].Type != TypeSessionStart {
		return nil, fmt.Errorf("会话 %s 缺少 session/start 事件", path)
	}
	var start SessionStart
	if err := events[0].Decode(&start); err != nil {
		return nil, err
	}
	if start.FormatVersion != FormatVersion {
		return nil, fmt.Errorf("会话格式版本 %d 与当前版本 %d 不兼容", start.FormatVersion, FormatVersion)
	}
	l, err := Open(path)
	if err != nil {
		return nil, err
	}
	return &Session{ID: start.ID, WorkDir: start.WorkDir, Model: start.Model, log: l}, nil
}

// OpenOrStart 有日志就续跑，没有就新建。第二个返回值表示是否续跑。
func OpenOrStart(path, id, workDir, model string) (*Session, bool, error) {
	_, err := os.Stat(path)
	switch {
	case err == nil:
		s, err := Resume(path)
		return s, true, err
	case errors.Is(err, os.ErrNotExist):
		s, err := Start(path, id, workDir, model)
		return s, false, err
	default:
		return nil, false, fmt.Errorf("检查会话文件失败: %w", err)
	}
}

// Path 返回会话日志路径。
func (s *Session) Path() string { return s.log.Path() }

// Close 关闭会话日志。
func (s *Session) Close() error { return s.log.Close() }

func (s *Session) append(typ string, data any) error {
	_, err := s.log.Append(typ, data)
	return err
}

// AppendSystemPrompt 记录系统提示。内容没变则不写，避免每轮重复一条同样的事件。
func (s *Session) AppendSystemPrompt(content string) error {
	last, err := s.LastSystemPrompt()
	if err != nil {
		return err
	}
	if last == content {
		return nil
	}
	return s.append(TypeSystemPrompt, SystemPrompt{Content: content, Hash: Hash(content)})
}

// LastSystemPrompt 返回最近一次记录的系统提示，没有则返回空串。
func (s *Session) LastSystemPrompt() (string, error) {
	events, err := Read(s.log.Path())
	if err != nil {
		return "", err
	}
	last := ""
	for _, ev := range events {
		if ev.Type != TypeSystemPrompt {
			continue
		}
		var d SystemPrompt
		if err := ev.Decode(&d); err != nil {
			return "", err
		}
		last = d.Content
	}
	return last, nil
}

// AppendTurnStart 记录一轮开始。
func (s *Session) AppendTurnStart(turn int) error {
	return s.append(TypeTurnStart, TurnStart{Turn: turn})
}

// LastTurn 返回已记录的最大轮次，续跑时从它的下一轮接着编号。
func (s *Session) LastTurn() (int, error) {
	events, err := Read(s.log.Path())
	if err != nil {
		return 0, err
	}
	last := 0
	for _, ev := range events {
		if ev.Type != TypeTurnStart {
			continue
		}
		var d TurnStart
		if err := ev.Decode(&d); err != nil {
			return 0, err
		}
		if d.Turn > last {
			last = d.Turn
		}
	}
	return last, nil
}

// AppendUserMessage 记录进入模型的外部输入。
func (s *Session) AppendUserMessage(content string) error {
	return s.append(TypeUserMessage, UserMessage{Content: content})
}

// AppendAssistantMessage 记录一次模型回复。
func (s *Session) AppendAssistantMessage(m schema.Message, phase string) error {
	calls := make([]Call, len(m.ToolCalls))
	for i, c := range m.ToolCalls {
		calls[i] = Call{ID: c.ID, Name: c.Name, Arguments: c.Arguments}
	}
	var usage *Usage
	if m.Usage != nil {
		usage = &Usage{PromptTokens: m.Usage.PromptTokens, CompletionTokens: m.Usage.CompletionTokens}
	}
	return s.append(TypeAssistantMessage, AssistantMessage{
		Phase:     phase,
		Content:   m.Content,
		ToolCalls: calls,
		Usage:     usage,
	})
}

// AppendAssistantError 记录一次失败的模型调用。
func (s *Session) AppendAssistantError(turn int, phase string, errorKind errkind.Kind, message string) error {
	return s.append(TypeAssistantError, AssistantError{
		Turn:      turn,
		Phase:     phase,
		ErrorKind: errorKind,
		Error:     message,
	})
}

// AppendToolResult 记录单次工具执行的结果。
func (s *Session) AppendToolResult(res schema.ToolResult, name string, durationMS int64) error {
	return s.append(TypeToolResult, ToolResult{
		CallID:     res.ToolCallID,
		Name:       name,
		Output:     res.Output,
		IsError:    res.IsError,
		ErrorKind:  res.ErrorKind,
		DurationMS: durationMS,
	})
}

// AppendPolicyDecision 记录一次策略判定。
// 被拒绝的调用随后仍会写 tool/result：拒绝理由通过它回到模型，这条事件只用于投影与审计。
func (s *Session) AppendPolicyDecision(callID, decision, reason string) error {
	return s.append(TypePolicyDecision, PolicyDecision{CallID: callID, Decision: decision, Reason: reason})
}

// AppendTurnEnd 记录一轮的结束原因。
func (s *Session) AppendTurnEnd(turn int, reason string) error {
	return s.append(TypeTurnEnd, TurnEnd{Turn: turn, Reason: reason})
}

// AppendSessionEnd 记录会话结束及其累计用量。
func (s *Session) AppendSessionEnd(reason string) (Usage, error) {
	usage, err := s.Usage()
	if err != nil {
		return Usage{}, err
	}
	return usage, s.append(TypeSessionEnd, SessionEnd{Reason: reason, Usage: usage})
}

// Messages 从日志派生模型输入。
func (s *Session) Messages(opts DeriveOptions) ([]schema.Message, error) {
	events, err := Read(s.log.Path())
	if err != nil {
		return nil, err
	}
	return DeriveMessages(events, opts)
}

// Usage 累加全部模型调用的用量。这是 I8 的投影：指标只从事件算，不另存计数器。
func (s *Session) Usage() (Usage, error) {
	events, err := Read(s.log.Path())
	if err != nil {
		return Usage{}, err
	}
	return SumUsage(events)
}

// SumUsage 把事件里的用量加起来。session/end 里的快照不参与，避免重复计数。
func SumUsage(events []Event) (Usage, error) {
	var total Usage
	for _, ev := range events {
		if ev.Type != TypeAssistantMessage {
			continue
		}
		var d AssistantMessage
		if err := ev.Decode(&d); err != nil {
			return Usage{}, err
		}
		if d.Usage == nil {
			continue
		}
		total.PromptTokens += d.Usage.PromptTokens
		total.CompletionTokens += d.Usage.CompletionTokens
	}
	return total, nil
}

// Hash 返回提示内容的短指纹，用于判断系统提示是否变化。
func Hash(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:8])
}
