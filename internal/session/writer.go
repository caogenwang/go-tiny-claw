package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/skills"
)

// Session owns a Store and a bounded, disposable event-prefix projection.
// Model messages are always constructed by DeriveMessages, never cached here.
type Session struct {
	ID      string
	WorkDir string
	Model   string

	mu         sync.Mutex
	store      Store
	seq        int64
	projection projection
	valid      bool
	appendErr  error
	closed     bool
	closeErr   error
}

// Start 新建会话并在文件里写下 session/start。
func Start(path, id, workDir, model string) (*Session, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("创建会话目录失败: %w", err)
	}
	f, err := CreateFileStore(path)
	if err != nil {
		return nil, err
	}
	return StartWithStore(context.Background(), f, id, workDir, model)
}

// Resume 打开已有会话，保留此前写下的全部事件。
func Resume(path string) (*Session, error) {
	f, err := OpenFileStore(path)
	if err != nil {
		return nil, err
	}
	return OpenWithStore(context.Background(), f)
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

// StartWithStore takes ownership, including closing the Store on failure.
// The bound stream must be empty. It does not create a platform resource.
func StartWithStore(ctx context.Context, store Store, id, workDir, model string) (*Session, error) {
	if store == nil {
		return nil, errors.New("缺少事件存储")
	}
	fail := func(err error) (*Session, error) { return nil, errors.Join(err, store.Close()) }
	head, err := store.Head(ctx)
	if err != nil {
		return fail(err)
	}
	if head != 0 {
		return fail(ErrConflict)
	}
	seq, err := store.Append(ctx, 0, TypeSessionStart, SessionStart{
		ID: id, WorkDir: workDir, Model: model, FormatVersion: FormatVersion,
	})
	if err != nil {
		return fail(err)
	}
	if seq != 1 {
		return fail(ErrCorrupt)
	}
	return OpenWithStore(ctx, store)
}

// OpenWithStore takes ownership and validates the committed prefix and format.
func OpenWithStore(ctx context.Context, store Store) (*Session, error) {
	if store == nil {
		return nil, errors.New("缺少事件存储")
	}
	s := &Session{store: store}
	if err := s.syncLocked(ctx); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	if s.seq == 0 {
		return nil, errors.Join(ErrCorrupt, s.Close())
	}
	start := s.projection.start
	s.ID, s.WorkDir, s.Model = start.ID, start.WorkDir, start.Model
	return s, nil
}

// Sequence returns the last observed event position without reading the store.
func (s *Session) Sequence() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seq
}

// Path is a JSONL compatibility hint; non-file stores have no filesystem path.
func (s *Session) Path() string {
	if f, ok := s.store.(*FileStore); ok {
		return f.Path()
	}
	return ""
}

// Close is idempotent, retains its error and releases all cached content.
func (s *Session) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		s.projection = projection{}
		s.valid = false
		s.closeErr = s.store.Close()
	}
	return s.closeErr
}

func (s *Session) append(typ string, data any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendLocked(typ, data)
}

func (s *Session) appendLocked(typ string, data any) error {
	return s.appendAtLocked(typ, data, nil)
}

func (s *Session) appendAtLocked(typ string, data any, prefix *int64) error {
	if s.closed {
		return ErrClosed
	}
	if s.appendErr != nil {
		return s.appendErr
	}
	ctx := context.Background() // cancellation must not silently skip final records
	if err := s.syncLocked(ctx); err != nil {
		s.appendErr = err
		return err
	}
	expected := s.seq
	if prefix != nil && *prefix != expected {
		s.appendErr = ErrConflict
		return ErrConflict
	}
	seq, err := s.store.Append(ctx, expected, typ, data)
	if err == nil && (seq <= expected || seq-expected != 1) {
		err = ErrCorrupt
	}
	if err == nil {
		err = s.syncLocked(ctx)
	}
	if err == nil && s.seq < seq {
		err = ErrCorrupt
	}
	if err != nil {
		s.appendErr = err
		s.invalidateLocked()
	}
	return err
}

// AppendSystemPrompt 记录系统提示。内容没变则不写，避免每轮重复一条同样的事件。
func (s *Session) AppendSystemPrompt(content string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	if s.appendErr != nil {
		return s.appendErr
	}
	if err := s.syncLocked(context.Background()); err != nil {
		return err
	}
	if s.projection.prompt == content {
		return nil
	}
	return s.appendLocked(TypeSystemPrompt, SystemPrompt{Content: content, Hash: Hash(content)})
}

// LastSystemPrompt 返回最近一次记录的系统提示，没有则返回空串。
func (s *Session) LastSystemPrompt() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.syncLocked(context.Background()); err != nil {
		return "", err
	}
	return s.projection.prompt, nil
}

// AppendRunTurn marks the first turn even when there is no user input.
func (s *Session) AppendRunTurn(turn int, first bool, bindings []skills.Binding) error {
	return s.AppendMeasuredTurn(turn, first, bindings, "")
}
func (s *Session) AppendMeasuredTurn(turn int, first bool, bindings []skills.Binding, id string) error {
	if !first {
		return s.AppendTurnStart(turn)
	}
	return s.StartRun(turn, bindings, id, nil)
}

func (s *Session) StartRun(turn int, bindings []skills.Binding, id string, config *RunConfig) error {
	return s.append(TypeTurnStart, TurnStart{Turn: turn, RunStart: true, RunID: id, Skills: bindings, Config: config})
}

// AppendTurnStart 记录一轮开始。
func (s *Session) AppendTurnStart(turn int) error {
	return s.append(TypeTurnStart, TurnStart{Turn: turn})
}

// LastTurn 返回已记录的最大轮次，续跑时从它的下一轮接着编号。
func (s *Session) LastTurn() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.syncLocked(context.Background()); err != nil {
		return 0, err
	}
	return s.projection.turn, nil
}

// AppendUserMessage 记录进入模型的外部输入。
func (s *Session) AppendUserMessage(content string) error {
	return s.append(TypeUserMessage, UserMessage{Content: content})
}

// AppendAssistantMessage 记录一次模型回复。
func (s *Session) AppendAssistantMessage(m schema.Message, phase string, models ...ModelObservation) error {
	calls := make([]Call, len(m.ToolCalls))
	for i, c := range m.ToolCalls {
		calls[i] = Call{ID: c.ID, Name: c.Name, Arguments: c.Arguments}
	}
	var usage *Usage
	if m.Usage != nil {
		usage = &Usage{PromptTokens: m.Usage.PromptTokens, CompletionTokens: m.Usage.CompletionTokens}
	}
	return s.append(TypeAssistantMessage, AssistantMessage{Models: models,
		Phase:     phase,
		Content:   m.Content,
		ToolCalls: calls,
		Usage:     usage,
	})
}

// AppendAssistantError 记录一次失败的模型调用。
func (s *Session) AppendAssistantError(turn int, phase string, errorKind errkind.Kind, message string, models ...ModelObservation) error {
	return s.append(TypeAssistantError, AssistantError{Models: models,
		Turn:      turn,
		Phase:     phase,
		ErrorKind: errorKind,
		Error:     message,
	})
}

// AppendToolResult 记录单次工具执行的结果。
func (s *Session) AppendToolResult(res schema.ToolResult, name string, durationMS int64) error {
	return s.AppendMeasuredTool(res, name, durationMS, nil)
}
func (s *Session) AppendMeasuredTool(res schema.ToolResult, name string, durationMS int64, obs *ToolObservation) error {
	return s.append(TypeToolResult, ToolResult{Observation: obs,
		ArtifactRef: res.ArtifactRef,
		Image:       res.Image,
		CallID:      res.ToolCallID,
		Skills:      res.Skills,
		Name:        name,
		Output:      res.Output,
		IsError:     res.IsError,
		ErrorKind:   res.ErrorKind,
		DurationMS:  durationMS,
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
func (s *Session) AppendSessionEnd(reason string) (Usage, error) { return s.AppendRunEnd(reason, nil) }
func (s *Session) AppendRunEnd(reason string, outcome *RunOutcome) (Usage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.syncLocked(context.Background()); err != nil {
		return Usage{}, err
	}
	usage := s.projection.usage
	return usage, s.appendLocked(TypeSessionEnd, SessionEnd{Reason: reason, Usage: usage, Run: outcome})
}

// Messages 从日志派生模型输入。
func (s *Session) Messages(opts DeriveOptions) ([]schema.Message, error) {
	events, err := s.Events(context.Background())
	if err != nil {
		return nil, err
	}
	return DeriveMessages(events, opts)
}

// Usage 累加全部模型调用的用量。这是 I8 的投影：指标只从事件算，不另存计数器。
func (s *Session) Usage() (Usage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.syncLocked(context.Background()); err != nil {
		return Usage{}, err
	}
	return s.projection.usage, nil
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
		var err error
		total, err = addUsage(total, *d.Usage)
		if err != nil {
			return Usage{}, err
		}
	}
	return total, nil
}

// Hash 返回提示内容的短指纹，用于判断系统提示是否变化。
func Hash(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:8])
}
