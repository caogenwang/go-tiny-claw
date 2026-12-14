package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/observability"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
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
	toolName  string // 为空时请求 noop
	calls     int32
}

func (p *scriptedProvider) Generate(context.Context, []schema.Message, []schema.ToolDefinition) (*schema.Message, error) {
	n := atomic.AddInt32(&p.calls, 1)
	if int(n) <= p.toolTurns {
		name := p.toolName
		if name == "" {
			name = "noop"
		}
		return &schema.Message{
			Role: schema.RoleAssistant,
			ToolCalls: []schema.ToolCall{{
				ID:        fmt.Sprintf("call-%d", n),
				Name:      name,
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
func (r *slowRegistry) Spec(string) (tools.ToolSpec, bool)         { return tools.ToolSpec{}, false }

func (r *slowRegistry) Execute(_ context.Context, call schema.ToolCall) schema.ToolResult {
	time.Sleep(r.delay)
	return schema.ToolResult{ToolCallID: call.ID, Output: "ok"}
}

func TestRunStopsAtMaxTurns(t *testing.T) {
	sess := newTestSession(t, "test-max-turns")
	eng := NewAgentEngine(&scriptedProvider{toolTurns: 100}, &slowRegistry{}, false, WithMaxTurns(3))

	err := eng.Run(context.Background(), sess, "测试任务", nil)
	if !errors.Is(err, ErrMaxTurnsExceeded) {
		t.Fatalf("期望 ErrMaxTurnsExceeded，实际: %v", err)
	}
}

func TestRunFinishesWhenModelStopsCallingTools(t *testing.T) {
	sess := newTestSession(t, "test-clean-exit")
	eng := NewAgentEngine(&scriptedProvider{toolTurns: 2}, &slowRegistry{}, false)

	if err := eng.Run(context.Background(), sess, "测试任务", nil); err != nil {
		t.Fatalf("期望正常结束，实际报错: %v", err)
	}
}

// 回归：turn/end 的区间必须只覆盖本轮。手工埋点曾把 defer 写在 for 里，
// 导致所有 Turn 的耗时都等于整个 Run 的耗时；现在 trace 从事件派生，
// 每轮区间是 [turn/start, turn/end]，天然只覆盖本轮。
func TestTurnSpansCoverOnlyTheirOwnTurn(t *testing.T) {
	sess := newTestSession(t, "test-turn-spans")
	const perTurn = 40 * time.Millisecond
	eng := NewAgentEngine(&scriptedProvider{toolTurns: 3}, &slowRegistry{delay: perTurn}, false)

	if err := eng.Run(context.Background(), sess, "测试任务", nil); err != nil {
		t.Fatalf("期望正常结束，实际报错: %v", err)
	}

	events, err := session.Read(sess.Path())
	if err != nil {
		t.Fatalf("读取事件日志: %v", err)
	}
	root := observability.DeriveTrace(events)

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
	eng := NewAgentEngine(provider, &slowRegistry{}, false)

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
	eng := NewAgentEngine(&scriptedProvider{toolTurns: 2}, &slowRegistry{}, false)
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
	eng := NewAgentEngine(&scriptedProvider{toolTurns: 100}, &slowRegistry{}, false, WithMaxTurns(2))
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

	eng = NewAgentEngine(&scriptedProvider{toolTurns: 0}, &slowRegistry{}, false)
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
	eng := NewAgentEngine(p, &slowRegistry{}, false, WithMaxTokens(1000))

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
	eng := NewAgentEngine(&blockingProvider{delay: 5 * time.Second}, &slowRegistry{}, false,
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

// fakeRegistry 让测试控制工具的副作用声明，并统计工具实现是否真的被执行。
type fakeRegistry struct {
	specs    map[string]tools.ToolSpec
	executed int32
}

func (r *fakeRegistry) Register(tools.BaseTool)                    {}
func (r *fakeRegistry) Use(tools.MiddlewareFunc)                   {}
func (r *fakeRegistry) GetAvailableTools() []schema.ToolDefinition { return nil }

func (r *fakeRegistry) Spec(name string) (tools.ToolSpec, bool) {
	spec, ok := r.specs[name]
	return spec, ok
}

func (r *fakeRegistry) Execute(_ context.Context, call schema.ToolCall) schema.ToolResult {
	atomic.AddInt32(&r.executed, 1)
	return schema.ToolResult{ToolCallID: call.ID, Output: "已执行"}
}

// I5：删掉业务策略后，有副作用的工具必须自动被拒——默认值是拒绝，不是放行。
// 拒绝要可见：tool/result 带 denied 回到模型，policy/decision 留在日志里。
func TestDefaultPolicyDeniesSideEffectTools(t *testing.T) {
	sess := newTestSession(t, "test-i5")
	r := &fakeRegistry{specs: map[string]tools.ToolSpec{
		"write_file": {SideEffect: true},
		"read_file":  {},
	}}

	eng := NewAgentEngine(&scriptedProvider{toolTurns: 1, toolName: "write_file"}, r, false)
	if err := eng.Run(context.Background(), sess, "写个文件", nil); err != nil {
		t.Fatalf("工具被拒不是任务失败，不应报错: %v", err)
	}
	if got := atomic.LoadInt32(&r.executed); got != 0 {
		t.Fatalf("有副作用的工具被执行了 %d 次", got)
	}

	events, err := session.Read(sess.Path())
	if err != nil {
		t.Fatalf("读取事件日志: %v", err)
	}
	var decisions []string
	var result *session.ToolResult
	for _, ev := range events {
		switch ev.Type {
		case session.TypePolicyDecision:
			var d session.PolicyDecision
			if err := ev.Decode(&d); err != nil {
				t.Fatalf("解析 policy/decision: %v", err)
			}
			decisions = append(decisions, d.Decision)
		case session.TypeToolResult:
			var d session.ToolResult
			if err := ev.Decode(&d); err != nil {
				t.Fatalf("解析 tool/result: %v", err)
			}
			result = &d
		}
	}
	if !reflect.DeepEqual(decisions, []string{string(policy.Deny)}) {
		t.Fatalf("策略判定 = %v，期望一次 deny", decisions)
	}
	if result == nil || !result.IsError || result.ErrorKind != errkind.Denied {
		t.Fatalf("被拒结果未记为 denied: %#v", result)
	}
	if !strings.Contains(result.Output, "策略拒绝") {
		t.Fatalf("拒绝理由没有回到模型: %q", result.Output)
	}

	// 拒绝事件不能破坏派生：模型输入仍然等于当时的日志前缀。
	if _, err := sess.Messages(session.DeriveOptions{IncludeSystemPrompt: true}); err != nil {
		t.Fatalf("含策略事件的日志派生失败: %v", err)
	}
}

// 同一份日志里：只读工具默认放行，显式授予后写工具才执行。
func TestPolicyGrantsAndReadOnlyDefaults(t *testing.T) {
	cases := []struct {
		name   string
		tool   string
		policy EngineOption
		want   int32
	}{
		{"只读默认放行", "read_file", nil, 1},
		{"写工具显式授予后执行", "write_file", WithPolicy(policy.AllowAll), 1},
		{"写工具未授予则拒绝", "write_file", nil, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := newTestSession(t, "test-policy-grant")
			r := &fakeRegistry{specs: map[string]tools.ToolSpec{
				"write_file": {SideEffect: true},
				"read_file":  {},
			}}
			var opts []EngineOption
			if tc.policy != nil {
				opts = append(opts, tc.policy)
			}
			eng := NewAgentEngine(&scriptedProvider{toolTurns: 1, toolName: tc.tool}, r, false, opts...)
			if err := eng.Run(context.Background(), sess, "测试任务", nil); err != nil {
				t.Fatalf("运行失败: %v", err)
			}
			if got := atomic.LoadInt32(&r.executed); got != tc.want {
				t.Fatalf("工具执行 %d 次，期望 %d", got, tc.want)
			}
		})
	}
}

// bigOutputRegistry 每次执行返回一段长文本，用于把上下文快速堆到压缩阈值以上。
type bigOutputRegistry struct {
	fakeRegistry
}

func (r *bigOutputRegistry) Execute(_ context.Context, call schema.ToolCall) schema.ToolResult {
	return schema.ToolResult{ToolCallID: call.ID, Output: strings.Repeat("x", 400)}
}

// 上下文超限时主循环应压缩并继续，压缩决策落成 context/compacted 事件，任务不被压崩。
func TestRunCompactsWhenContextOverflows(t *testing.T) {
	sess := newTestSession(t, "test-compact")
	r := &bigOutputRegistry{fakeRegistry{specs: map[string]tools.ToolSpec{"noop": {}}}}

	eng := NewAgentEngine(&scriptedProvider{toolTurns: 6, toolName: "noop"}, r, false,
		WithCompactPolicy(session.CompactPolicy{TriggerTokens: 20, RetainTurns: 1}))
	if err := eng.Run(context.Background(), sess, "跑几步", nil); err != nil {
		t.Fatalf("压缩不应导致任务失败: %v", err)
	}

	events, err := session.Read(sess.Path())
	if err != nil {
		t.Fatalf("读会话日志: %v", err)
	}
	compacted := 0
	for _, ev := range events {
		if ev.Type == session.TypeContextCompacted {
			compacted++
		}
	}
	if compacted == 0 {
		t.Fatal("上下文超限后没有写 context/compacted 事件")
	}
}

// summaryProvider 把摘要调用和任务调用分开：摘要调用的系统提示以「上下文压缩器」开头。
type summaryProvider struct {
	taskCalls int32
}

func (p *summaryProvider) Generate(_ context.Context, msgs []schema.Message, _ []schema.ToolDefinition) (*schema.Message, error) {
	if len(msgs) > 0 && msgs[0].Role == schema.RoleSystem && strings.Contains(msgs[0].Content, "上下文压缩器") {
		return &schema.Message{Role: schema.RoleAssistant, Content: "早期定了用 result.txt"}, nil
	}
	if atomic.AddInt32(&p.taskCalls, 1) == 1 {
		return &schema.Message{
			Role:      schema.RoleAssistant,
			ToolCalls: []schema.ToolCall{{ID: "c1", Name: "noop", Arguments: json.RawMessage(`{}`)}},
		}, nil
	}
	return &schema.Message{Role: schema.RoleAssistant, Content: "完成"}, nil
}

// 摘要式压缩接线：压缩触发时引擎调一次摘要器，摘要写进 context/compacted，
// 重放时也作为一条消息注入模型输入（I1 延伸）。
func TestRunCompactsWithSummary(t *testing.T) {
	sess := newTestSession(t, "test-compact-summary")
	r := &bigOutputRegistry{fakeRegistry{specs: map[string]tools.ToolSpec{"noop": {}}}}

	eng := NewAgentEngine(&summaryProvider{}, r, false,
		WithCompactPolicy(session.CompactPolicy{TriggerTokens: 20, RetainTurns: 1}))
	if err := eng.Run(context.Background(), sess, "跑几步", nil); err != nil {
		t.Fatalf("压缩不应导致任务失败: %v", err)
	}

	events, err := session.Read(sess.Path())
	if err != nil {
		t.Fatalf("读会话日志: %v", err)
	}
	found := false
	for _, ev := range events {
		if ev.Type != session.TypeContextCompacted {
			continue
		}
		var d session.ContextCompacted
		if err := ev.Decode(&d); err != nil {
			t.Fatal(err)
		}
		if d.Summary != "" {
			found = true
		}
	}
	if !found {
		t.Fatal("压缩没有产生带 summary 的 context/compacted 事件")
	}
}

// failingRegistry 每次执行都返回错误，用于模拟同参反复失败。
type failingRegistry struct {
	fakeRegistry
	executed int32
}

func (r *failingRegistry) Execute(_ context.Context, call schema.ToolCall) schema.ToolResult {
	atomic.AddInt32(&r.executed, 1)
	return schema.ToolResult{ToolCallID: call.ID, Output: "boom", IsError: true, ErrorKind: errkind.Internal}
}

// E5：同参连续失败 ≥3 次后，内核拒绝下一次重试。拒绝走 policy/decision，
// 不再把纠正指令伪装成用户发言注入日志。
func TestRepeatFailureDeniedByPolicy(t *testing.T) {
	sess := newTestSession(t, "test-repeat-failure")
	r := &failingRegistry{fakeRegistry: fakeRegistry{specs: map[string]tools.ToolSpec{"noop": {}}}}

	eng := NewAgentEngine(&scriptedProvider{toolTurns: 4, toolName: "noop"}, r, false)
	if err := eng.Run(context.Background(), sess, "反复失败", nil); err != nil {
		t.Fatalf("死循环防护不应导致任务失败: %v", err)
	}

	if got := atomic.LoadInt32(&r.executed); got != 3 {
		t.Fatalf("工具实际执行 %d 次，期望 3 次（第 4 次被拒绝）", got)
	}

	events, err := session.Read(sess.Path())
	if err != nil {
		t.Fatalf("读取事件日志: %v", err)
	}
	var decisions []string
	var denyReason string
	for _, ev := range events {
		if ev.Type != session.TypePolicyDecision {
			continue
		}
		var d session.PolicyDecision
		if err := ev.Decode(&d); err != nil {
			t.Fatalf("解析 policy/decision: %v", err)
		}
		decisions = append(decisions, d.Decision)
		if d.Decision == string(policy.Deny) {
			denyReason = d.Reason
		}
	}
	if want := []string{string(policy.Allow), string(policy.Allow), string(policy.Allow), string(policy.Deny)}; !reflect.DeepEqual(decisions, want) {
		t.Fatalf("策略判定 = %v，期望三次放行后一次拒绝", decisions)
	}
	if !strings.Contains(denyReason, "死循环") {
		t.Fatalf("拒绝理由应说明死循环防护: %q", denyReason)
	}
}

// Ask 判定要经审批通道：装配了 Approver 由它放行或拒绝，未装配仍按拒绝（不放行没人批准的请求）。
func TestDecideAskUsesApprover(t *testing.T) {
	askPolicy := func(context.Context, policy.Call) policy.Verdict {
		return policy.Verdict{Decision: policy.Ask, Reason: "高危操作"}
	}
	call := schema.ToolCall{ID: "c1", Name: "bash", Arguments: json.RawMessage(`{"command":"rm -rf x"}`)}
	newEngine := func(a policy.Approver) *AgentEngine {
		r := &fakeRegistry{specs: map[string]tools.ToolSpec{"bash": {SideEffect: true}}}
		return NewAgentEngine(&scriptedProvider{}, r, false, WithPolicy(askPolicy), WithApprover(a))
	}

	t.Run("审批放行", func(t *testing.T) {
		eng := newEngine(func(context.Context, policy.Call, string) (bool, string) {
			return true, "同意"
		})
		if got := eng.decide(context.Background(), call); got.Decision != policy.Allow {
			t.Fatalf("审批放行后判定 = %s，期望 allow（理由: %s）", got.Decision, got.Reason)
		}
	})

	t.Run("审批拒绝", func(t *testing.T) {
		eng := newEngine(func(context.Context, policy.Call, string) (bool, string) {
			return false, "太危险"
		})
		got := eng.decide(context.Background(), call)
		if got.Decision != policy.Deny || !strings.Contains(got.Reason, "太危险") {
			t.Fatalf("审批拒绝后判定 = %s（理由: %s），期望 deny 且理由含「太危险」", got.Decision, got.Reason)
		}
	})

	t.Run("无审批通道按拒绝", func(t *testing.T) {
		eng := newEngine(nil)
		got := eng.decide(context.Background(), call)
		if got.Decision != policy.Deny || !strings.Contains(got.Reason, "没有审批通道") {
			t.Fatalf("无审批通道时判定 = %s（理由: %s），期望 deny 且理由含「没有审批通道」", got.Decision, got.Reason)
		}
	})
}

// inboxProvider 第一轮请求一次工具并往 inbox 推一条消息，之后收尾。
type inboxProvider struct {
	inbox *Inbox
	n     int
}

func (p *inboxProvider) Generate(_ context.Context, _ []schema.Message, _ []schema.ToolDefinition) (*schema.Message, error) {
	p.n++
	if p.n == 1 {
		p.inbox.Push("中途消息")
		return &schema.Message{
			Role:      schema.RoleAssistant,
			ToolCalls: []schema.ToolCall{{ID: "a", Name: "noop", Arguments: json.RawMessage(`{}`)}},
		}, nil
	}
	return &schema.Message{Role: schema.RoleAssistant, Content: "完成"}, nil
}

// 运行中到达的消息在轮边界落盘，下一轮派生即带上（I1/I2）。
func TestRunDrainsInboxAtTurnBoundary(t *testing.T) {
	sess := newTestSession(t, "test-inbox")
	r := &fakeRegistry{specs: map[string]tools.ToolSpec{"noop": {}}}
	inbox := new(Inbox)
	eng := NewAgentEngine(&inboxProvider{inbox: inbox}, r, false, WithInbox(inbox), WithMaxTurns(5))

	if err := eng.Run(context.Background(), sess, "初始任务", nil); err != nil {
		t.Fatalf("Run: %v", err)
	}

	msgs, err := sess.Messages(session.DeriveOptions{IncludeSystemPrompt: true})
	if err != nil {
		t.Fatalf("派生: %v", err)
	}
	var sawMid bool
	for _, m := range msgs {
		if m.Role == schema.RoleUser && m.Content == "中途消息" {
			sawMid = true
		}
	}
	if !sawMid {
		t.Fatalf("中途消息未进入派生上下文: %v", msgs)
	}
	if inbox.HasPending() {
		t.Fatal("inbox 应已排空")
	}
}

// repliesProvider 按顺序返回预设的纯文本回复，用来区分同一轮里的思考与行动两次调用。
type repliesProvider struct {
	replies []string
	n       int
}

func (p *repliesProvider) Generate(context.Context, []schema.Message, []schema.ToolDefinition) (*schema.Message, error) {
	if p.n >= len(p.replies) {
		return nil, errors.New("预设回复已用完")
	}
	reply := p.replies[p.n]
	p.n++
	return &schema.Message{Role: schema.RoleAssistant, Content: reply}, nil
}

// plainReporter 只实现 Reporter 的四个方法，按顺序记下收到的回调。
type plainReporter struct {
	calls []string
}

func (r *plainReporter) OnThinking(context.Context)                         { r.calls = append(r.calls, "thinking") }
func (r *plainReporter) OnToolCall(context.Context, string, string)         {}
func (r *plainReporter) OnToolResult(context.Context, string, string, bool) {}
func (r *plainReporter) OnMessage(_ context.Context, content string) {
	r.calls = append(r.calls, "message:"+content)
}

// thoughtReporter 额外实现可选的 ThoughtReporter，并在收到思考正文时核对它已经落盘。
type thoughtReporter struct {
	plainReporter
	t    *testing.T
	sess *session.Session
}

func (r *thoughtReporter) OnThought(_ context.Context, content string) {
	r.calls = append(r.calls, "thought:"+content)

	events, err := session.Read(r.sess.Path())
	if err != nil {
		r.t.Errorf("读取事件日志: %v", err)
		return
	}
	last := events[len(events)-1]
	if last.Type != session.TypeAssistantMessage {
		r.t.Errorf("上报思考正文时日志末条是 %s，期望 assistant/message", last.Type)
		return
	}
	var d session.AssistantMessage
	if err := last.Decode(&d); err != nil {
		r.t.Errorf("解析末条事件: %v", err)
		return
	}
	if d.Phase != session.PhaseThinking || d.Content != content {
		r.t.Errorf("上报的思考正文与日志不一致：日志 phase=%q content=%q，上报 %q", d.Phase, d.Content, content)
	}
}

// 思考阶段的正文经可选的 ThoughtReporter 上报：先落盘、后上报，顺序在行动消息之前；
// 思考为空时不上报。
func TestThinkingContentReachesThoughtReporter(t *testing.T) {
	cases := []struct {
		name    string
		replies []string
		want    []string
	}{
		{
			name:    "有思考正文",
			replies: []string{"先看日志，再给结论", "任务完成"},
			want:    []string{"thinking", "thought:先看日志，再给结论", "message:任务完成"},
		},
		{
			name:    "思考为空则不上报",
			replies: []string{"", "任务完成"},
			want:    []string{"thinking", "message:任务完成"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := newTestSession(t, "test-thought")
			rep := &thoughtReporter{t: t, sess: sess}
			eng := NewAgentEngine(&repliesProvider{replies: tc.replies}, &slowRegistry{}, true)

			if err := eng.Run(context.Background(), sess, "测试任务", rep); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if !reflect.DeepEqual(rep.calls, tc.want) {
				t.Fatalf("回调顺序不符\n期望: %v\n实际: %v", tc.want, rep.calls)
			}
		})
	}
}

func TestThinkingWithBlankActionFails(t *testing.T) {
	sess := newTestSession(t, "blank-action")
	eng := NewAgentEngine(&repliesProvider{replies: []string{"阶段输出", " \n\t"}}, &slowRegistry{}, true)
	if err := eng.Run(context.Background(), sess, "测试任务", nil); err == nil {
		t.Fatal("blank action without tool calls reported success")
	}
}

// ThoughtReporter 是可选的：没实现它的通道（以及 nil）在开启思考时照常运行。
func TestThinkingWithoutThoughtReporter(t *testing.T) {
	t.Run("只实现 Reporter", func(t *testing.T) {
		sess := newTestSession(t, "test-plain")
		rep := &plainReporter{}
		eng := NewAgentEngine(&repliesProvider{replies: []string{"思考", "任务完成"}}, &slowRegistry{}, true)

		if err := eng.Run(context.Background(), sess, "测试任务", rep); err != nil {
			t.Fatalf("Run: %v", err)
		}
		want := []string{"thinking", "message:任务完成"}
		if !reflect.DeepEqual(rep.calls, want) {
			t.Fatalf("回调顺序不符\n期望: %v\n实际: %v", want, rep.calls)
		}
	})

	t.Run("Reporter 为 nil", func(t *testing.T) {
		sess := newTestSession(t, "test-nil")
		eng := NewAgentEngine(&repliesProvider{replies: []string{"思考", "任务完成"}}, &slowRegistry{}, true)

		if err := eng.Run(context.Background(), sess, "测试任务", nil); err != nil {
			t.Fatalf("Run: %v", err)
		}
	})
}
