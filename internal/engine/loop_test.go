package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/observability"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

// newTestSession 为一次测试运行建一份独立的事件日志。
func newTestSession(t *testing.T, id string) *session.Session {
	t.Helper()
	dir := t.TempDir()
	sess, err := session.Start(filepath.Join(dir, ".claw", "sessions", id+".jsonl"), id, dir, "test-model")
	if err != nil {
		t.Fatalf("创建会话失败: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess
}

// scriptedProvider 前 toolTurns 轮各请求一次工具调用，之后返回纯文本结束任务。
type scriptedProvider struct {
	toolTurns int
	calls     int32
}

func (p *scriptedProvider) Generate(context.Context, []schema.Message, []schema.ToolDefinition) (*schema.Message, error) {
	n := atomic.AddInt32(&p.calls, 1)
	if int(n) <= p.toolTurns {
		return &schema.Message{
			Role: schema.RoleAssistant,
			ToolCalls: []schema.ToolCall{{
				ID:        fmt.Sprintf("call-%d", n),
				Name:      "noop",
				Arguments: json.RawMessage(`{}`),
			}},
		}, nil
	}
	return &schema.Message{Role: schema.RoleAssistant, Content: "任务完成"}, nil
}

// slowRegistry 每次执行固定耗时，使每个 Turn Span 的时长可被区分。
type slowRegistry struct {
	delay time.Duration
}

func (r *slowRegistry) Register(tools.BaseTool)                    {}
func (r *slowRegistry) Use(tools.MiddlewareFunc)                   {}
func (r *slowRegistry) GetAvailableTools() []schema.ToolDefinition { return nil }

func (r *slowRegistry) Execute(_ context.Context, call schema.ToolCall) schema.ToolResult {
	time.Sleep(r.delay)
	return schema.ToolResult{ToolCallID: call.ID, Output: "ok"}
}

func TestRunStopsAtMaxTurns(t *testing.T) {
	sess := newTestSession(t, "test-max-turns")
	eng := NewAgentEngine(&scriptedProvider{toolTurns: 100}, &slowRegistry{}, false, false, WithMaxTurns(3))

	err := eng.Run(context.Background(), sess, "测试任务", nil)
	if !errors.Is(err, ErrMaxTurnsExceeded) {
		t.Fatalf("期望 ErrMaxTurnsExceeded，实际: %v", err)
	}
}

func TestRunFinishesWhenModelStopsCallingTools(t *testing.T) {
	sess := newTestSession(t, "test-clean-exit")
	eng := NewAgentEngine(&scriptedProvider{toolTurns: 2}, &slowRegistry{}, false, false)

	if err := eng.Run(context.Background(), sess, "测试任务", nil); err != nil {
		t.Fatalf("期望正常结束，实际报错: %v", err)
	}
}

// 回归：defer turnSpan.EndSpan() 曾写在 for 循环里，
// 导致所有 Turn 的耗时都等于整个 Run 的耗时，Trace 无法用于归因。
func TestTurnSpansCoverOnlyTheirOwnTurn(t *testing.T) {
	sess := newTestSession(t, "test-turn-spans")
	const perTurn = 40 * time.Millisecond
	eng := NewAgentEngine(&scriptedProvider{toolTurns: 3}, &slowRegistry{delay: perTurn}, false, false)

	if err := eng.Run(context.Background(), sess, "测试任务", nil); err != nil {
		t.Fatalf("期望正常结束，实际报错: %v", err)
	}

	root := loadTrace(t, sess.WorkDir)
	if root.DurationMs < int64(3*perTurn/time.Millisecond) {
		t.Fatalf("根 Span 时长 %dms 不足三轮工具耗时", root.DurationMs)
	}

	turns := make(map[string]*observability.Span)
	for _, child := range root.Children {
		if strings.HasPrefix(child.Name, "Turn-") {
			turns[child.Name] = child
		}
	}
	// 三轮工具调用 + 一轮纯文本收尾
	if len(turns) != 4 {
		t.Fatalf("期望 4 个 Turn Span，实际 %d 个", len(turns))
	}

	for i := 1; i <= 3; i++ {
		name := fmt.Sprintf("Turn-%d", i)
		span, ok := turns[name]
		if !ok {
			t.Fatalf("缺少 %s", name)
		}
		if span.DurationMs < int64(perTurn/time.Millisecond) {
			t.Fatalf("%s 时长 %dms 短于其工具耗时，Span 边界有误", name, span.DurationMs)
		}
		if span.DurationMs*2 > root.DurationMs {
			t.Fatalf("%s 时长 %dms 接近根 Span 的 %dms，说明 Turn Span 覆盖了整个 Run",
				name, span.DurationMs, root.DurationMs)
		}
	}
}

func loadTrace(t *testing.T, workDir string) *observability.Span {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(workDir, ".claw", "traces", "trace_*.json"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("期望恰好一个 trace 文件，实际 %v (err=%v)", matches, err)
	}
	raw, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatalf("读取 trace 失败: %v", err)
	}
	var span observability.Span
	if err := json.Unmarshal(raw, &span); err != nil {
		t.Fatalf("解析 trace 失败: %v", err)
	}
	return &span
}

// recordingProvider 记下每次请求实际发出的消息，用于核对 I1。
type recordingProvider struct {
	inner *scriptedProvider
	seen  [][]schema.Message
}

func (p *recordingProvider) Generate(ctx context.Context, msgs []schema.Message, defs []schema.ToolDefinition) (*schema.Message, error) {
	p.seen = append(p.seen, append([]schema.Message(nil), msgs...))
	return p.inner.Generate(ctx, msgs, defs)
}

// TestRequestsMatchDerivedContext 是 I1 的直接证据：
// 每次请求实际发出的消息，必须等于从当时已有事件派生出来的消息。
func TestRequestsMatchDerivedContext(t *testing.T) {
	sess := newTestSession(t, "test-i1")
	provider := &recordingProvider{inner: &scriptedProvider{toolTurns: 2}}
	eng := NewAgentEngine(provider, &slowRegistry{}, false, false)

	if err := eng.Run(context.Background(), sess, "测试任务", nil); err != nil {
		t.Fatalf("期望正常结束，实际报错: %v", err)
	}

	events, err := session.Read(sess.Path())
	if err != nil {
		t.Fatalf("读取事件日志: %v", err)
	}

	// 每条 assistant/message 都在一次请求之后写下，因此它之前的事件就是该请求的输入。
	var boundaries []int64
	for _, ev := range events {
		if ev.Type == session.TypeAssistantMessage {
			boundaries = append(boundaries, ev.Seq)
		}
	}
	if len(boundaries) != len(provider.seen) {
		t.Fatalf("请求数 %d 与 assistant/message 数 %d 不一致", len(provider.seen), len(boundaries))
	}

	opts := session.DeriveOptions{IncludeSystemPrompt: true, MaxMessages: historyWindow}
	for i, seq := range boundaries {
		prefix := make([]session.Event, 0, len(events))
		for _, ev := range events {
			if ev.Seq < seq {
				prefix = append(prefix, ev)
			}
		}
		want, err := session.DeriveMessages(prefix, opts)
		if err != nil {
			t.Fatalf("第 %d 次请求派生失败: %v", i+1, err)
		}
		if !reflect.DeepEqual(want, provider.seen[i]) {
			t.Fatalf("第 %d 次请求与日志派生不一致\n派生: %#v\n实际: %#v", i+1, want, provider.seen[i])
		}
	}
}

// TestSessionEndReasons I4：每次结束都要能说出原因，且结束前有 turn/end。
func TestSessionEndReasons(t *testing.T) {
	sess := newTestSession(t, "test-i4")
	eng := NewAgentEngine(&scriptedProvider{toolTurns: 2}, &slowRegistry{}, false, false)
	if err := eng.Run(context.Background(), sess, "测试任务", nil); err != nil {
		t.Fatalf("期望正常结束，实际报错: %v", err)
	}

	turnReasons, endReason := readReasons(t, sess.Path())

	want := []string{session.ReasonContinue, session.ReasonContinue, session.ReasonModelStopped}
	if !reflect.DeepEqual(turnReasons, want) {
		t.Fatalf("turn/end 原因 = %v，期望 %v", turnReasons, want)
	}
	if endReason != session.ReasonModelStopped {
		t.Fatalf("session/end 原因 = %q，期望 %q", endReason, session.ReasonModelStopped)
	}
}

// readReasons 从事件日志读出每轮的结束原因与会话的结束原因。
// 顺带充当 I4 的判据：session/end 之前必须有 turn/end。
func readReasons(t *testing.T, path string) (turnReasons []string, endReason string) {
	t.Helper()
	events, err := session.Read(path)
	if err != nil {
		t.Fatalf("读取事件日志: %v", err)
	}
	for _, ev := range events {
		switch ev.Type {
		case session.TypeTurnEnd:
			var d session.TurnEnd
			if err := ev.Decode(&d); err != nil {
				t.Fatalf("解析 turn/end: %v", err)
			}
			turnReasons = append(turnReasons, d.Reason)
		case session.TypeSessionEnd:
			var d session.SessionEnd
			if err := ev.Decode(&d); err != nil {
				t.Fatalf("解析 session/end: %v", err)
			}
			if turnReasons == nil {
				t.Fatalf("session/end 之前没有 turn/end")
			}
			endReason = d.Reason
		}
	}
	return turnReasons, endReason
}

// TestResumeContinuesTurns U2/I7：同一份日志续跑时接着编号，历史不丢。
func TestResumeContinuesTurns(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".claw", "sessions", "resume.jsonl")

	first, err := session.Start(path, "resume", dir, "test-model")
	if err != nil {
		t.Fatalf("创建会话: %v", err)
	}
	eng := NewAgentEngine(&scriptedProvider{toolTurns: 100}, &slowRegistry{}, false, false, WithMaxTurns(2))
	if err := eng.Run(context.Background(), first, "第一段任务", nil); !errors.Is(err, ErrMaxTurnsExceeded) {
		t.Fatalf("期望轮数耗尽，实际: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("关闭会话: %v", err)
	}

	resumed, err := session.Resume(path)
	if err != nil {
		t.Fatalf("续跑失败: %v", err)
	}
	t.Cleanup(func() { _ = resumed.Close() })

	eng = NewAgentEngine(&scriptedProvider{toolTurns: 0}, &slowRegistry{}, false, false)
	if err := eng.Run(context.Background(), resumed, "第二段任务", nil); err != nil {
		t.Fatalf("续跑期望正常结束，实际: %v", err)
	}

	events, err := session.Read(path)
	if err != nil {
		t.Fatalf("读取事件日志: %v", err)
	}
	var turns []int
	for _, ev := range events {
		if ev.Type != session.TypeTurnStart {
			continue
		}
		var d session.TurnStart
		if err := ev.Decode(&d); err != nil {
			t.Fatalf("解析 turn/start: %v", err)
		}
		turns = append(turns, d.Turn)
	}
	if want := []int{1, 2, 3}; !reflect.DeepEqual(turns, want) {
		t.Fatalf("轮次编号 = %v，期望 %v", turns, want)
	}

	msgs, err := resumed.Messages(session.DeriveOptions{IncludeSystemPrompt: true})
	if err != nil {
		t.Fatalf("派生消息: %v", err)
	}
	var users int
	for _, m := range msgs {
		if m.Role == schema.RoleUser && m.ToolCallID == "" {
			users++
		}
	}
	if users != 2 {
		t.Fatalf("续跑后用户消息条数 = %d，期望 2（历史 + 新任务）", users)
	}
}

// usageProvider 在脚本化回复上附加固定用量，模拟真实 provider 的 token 计量。
type usageProvider struct {
	scriptedProvider
	usage schema.Usage
}

func (p *usageProvider) Generate(ctx context.Context, msgs []schema.Message, defs []schema.ToolDefinition) (*schema.Message, error) {
	msg, err := p.scriptedProvider.Generate(ctx, msgs, defs)
	if msg != nil {
		u := p.usage
		msg.Usage = &u
	}
	return msg, err
}

// blockingProvider 一直等到墙钟到点，模拟一次跑不完的模型调用。
type blockingProvider struct {
	delay time.Duration
}

func (p *blockingProvider) Generate(ctx context.Context, _ []schema.Message, _ []schema.ToolDefinition) (*schema.Message, error) {
	select {
	case <-time.After(p.delay):
		return &schema.Message{Role: schema.RoleAssistant, Content: "任务完成"}, nil
	case <-ctx.Done():
		// provider 的契约是「错误已分类」，这里按真实适配器的做法包装。
		return nil, errkind.Wrap(errkind.Timeout, ctx.Err())
	}
}

// 三闸中的 token 闸：累计用量到线后在下一轮开始前停下，结束原因是 budget。
func TestRunStopsAtTokenBudget(t *testing.T) {
	sess := newTestSession(t, "test-token-budget")
	p := &usageProvider{
		scriptedProvider: scriptedProvider{toolTurns: 100},
		usage:            schema.Usage{PromptTokens: 400, CompletionTokens: 100},
	}
	eng := NewAgentEngine(p, &slowRegistry{}, false, false, WithMaxTokens(1000))

	err := eng.Run(context.Background(), sess, "测试任务", nil)
	if !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("期望 ErrBudgetExceeded，实际: %v", err)
	}

	turnReasons, endReason := readReasons(t, sess.Path())
	if endReason != session.ReasonBudget {
		t.Fatalf("session/end 原因 = %q，期望 %q", endReason, session.ReasonBudget)
	}
	// 每次调用消耗 500，上限 1000：前两轮正常结束，第三轮开始前停下。
	if want := []string{session.ReasonContinue, session.ReasonContinue}; !reflect.DeepEqual(turnReasons, want) {
		t.Fatalf("turn/end 原因 = %v，期望 %v", turnReasons, want)
	}
}

// 三闸中的墙钟闸：到点后当前轮被取消，turn/end 与 session/end 都记 budget，
// 失败的那次调用按 I3 记为 timeout（是到点，不是崩溃）。
func TestRunStopsAtWallClockBudget(t *testing.T) {
	sess := newTestSession(t, "test-wallclock-budget")
	eng := NewAgentEngine(&blockingProvider{delay: 5 * time.Second}, &slowRegistry{}, false, false,
		WithMaxDuration(50*time.Millisecond))

	err := eng.Run(context.Background(), sess, "测试任务", nil)
	if !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("期望 ErrBudgetExceeded，实际: %v", err)
	}

	turnReasons, endReason := readReasons(t, sess.Path())
	if endReason != session.ReasonBudget {
		t.Fatalf("session/end 原因 = %q，期望 %q", endReason, session.ReasonBudget)
	}
	if want := []string{session.ReasonBudget}; !reflect.DeepEqual(turnReasons, want) {
		t.Fatalf("turn/end 原因 = %v，期望 %v", turnReasons, want)
	}

	events, err := session.Read(sess.Path())
	if err != nil {
		t.Fatalf("读取事件日志: %v", err)
	}
	var kinds []errkind.Kind
	for _, ev := range events {
		if ev.Type != session.TypeAssistantError {
			continue
		}
		var d session.AssistantError
		if err := ev.Decode(&d); err != nil {
			t.Fatalf("解析 assistant/error: %v", err)
		}
		kinds = append(kinds, d.ErrorKind)
	}
	if want := []errkind.Kind{errkind.Timeout}; !reflect.DeepEqual(kinds, want) {
		t.Fatalf("失败分类 = %v，期望 %v", kinds, want)
	}
}
