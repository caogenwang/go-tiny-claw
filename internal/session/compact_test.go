package session

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

// multiTurnEvents 构造 4 轮：前两轮各带一次工具调用，第 3 轮收尾，第 4 轮只开了头。
func multiTurnEvents() events {
	var ev events
	ev.add(TypeSessionStart, SessionStart{ID: "s", WorkDir: "/tmp", Model: "m", FormatVersion: FormatVersion})
	ev.add(TypeSystemPrompt, SystemPrompt{Content: "SYS", Hash: "h"})
	ev.add(TypeTurnStart, TurnStart{Turn: 1})
	ev.add(TypeUserMessage, UserMessage{Content: "任务"})
	ev.add(TypeAssistantMessage, AssistantMessage{Content: "第一步", ToolCalls: []Call{call("a", "read_file")}})
	ev.add(TypeToolResult, ToolResult{CallID: "a", Name: "read_file", Output: "第一步结果"})
	ev.add(TypeTurnEnd, TurnEnd{Turn: 1, Reason: ReasonContinue})
	ev.add(TypeTurnStart, TurnStart{Turn: 2})
	ev.add(TypeAssistantMessage, AssistantMessage{Content: "第二步", ToolCalls: []Call{call("b", "bash")}})
	ev.add(TypeToolResult, ToolResult{CallID: "b", Name: "bash", Output: "第二步结果"})
	ev.add(TypeTurnEnd, TurnEnd{Turn: 2, Reason: ReasonContinue})
	ev.add(TypeTurnStart, TurnStart{Turn: 3})
	ev.add(TypeAssistantMessage, AssistantMessage{Content: "完成"})
	ev.add(TypeTurnEnd, TurnEnd{Turn: 3, Reason: ReasonModelStopped})
	ev.add(TypeTurnStart, TurnStart{Turn: 4})
	return ev
}

// PlanDropped 只丢弃早于保留窗口的模型可见事件：任务输入、投影事件、当前轮都不动。
func TestPlanDroppedKeepsRecentTurns(t *testing.T) {
	ev := multiTurnEvents()
	dropped := PlanDropped(ev, 2) // 保留 turn 3、4，丢弃 turn 1、2

	want := []int64{5, 6, 9, 10} // turn1/2 的 assistant/message 与 tool/result（seq 见 multiTurnEvents）
	if !reflect.DeepEqual(dropped, want) {
		t.Fatalf("dropped = %v, 期望 %v", dropped, want)
	}
}

// 压缩后派生出的消息，必须等于把 context/compacted 落盘后重新派生的消息——I1 的延伸。
func TestCompactIfNeededIsRebuildable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".claw", "sessions", "c.jsonl")
	s, err := Start(path, "c", dir, "m")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer s.Close()

	if err := s.AppendSystemPrompt("SYS"); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendTurnStart(1); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendUserMessage("任务"); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendAssistantMessage(schema.Message{
		Role: schema.RoleAssistant, Content: "第一步",
		ToolCalls: []schema.ToolCall{{ID: "a", Name: "read_file", Arguments: json.RawMessage(`{}`)}},
	}, PhaseAction); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendToolResult(schema.ToolResult{ToolCallID: "a", Output: "第一步结果"}, "read_file", 1); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendTurnEnd(1, ReasonContinue); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendTurnStart(2); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendAssistantMessage(schema.Message{Role: schema.RoleAssistant, Content: "完成"}, PhaseAction); err != nil {
		t.Fatal(err)
	}

	opts := DeriveOptions{IncludeSystemPrompt: true}
	msgs, compressed, err := s.CompactIfNeeded(context.Background(), opts, CompactPolicy{TriggerTokens: 1, RetainTurns: 1}, nil, nil)
	if err != nil {
		t.Fatalf("CompactIfNeeded: %v", err)
	}
	if !compressed {
		t.Fatal("阈值极低时应触发压缩")
	}

	// 从磁盘重读，派生结果必须与 CompactIfNeeded 返回的一致。
	replay, err := s.Messages(opts)
	if err != nil {
		t.Fatalf("重读派生: %v", err)
	}
	if !reflect.DeepEqual(replay, msgs) {
		t.Fatalf("压缩后可重建性被破坏：\n重放=%v\n压缩=%v", replay, msgs)
	}

	// 被丢弃的早期轮不该再出现在模型输入里。
	for _, m := range msgs {
		if m.Content == "第一步" || m.Content == "第一步结果" {
			t.Fatalf("早期轮仍出现在压缩后消息里: %v", msgs)
		}
	}
}

// 零值策略禁用压缩，派生结果等价于直接派生。
func TestCompactIfNeededDisabledWhenZero(t *testing.T) {
	dir := t.TempDir()
	s, err := Start(filepath.Join(dir, "s.jsonl"), "s", dir, "m")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.AppendSystemPrompt("SYS"); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendTurnStart(1); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendUserMessage("任务"); err != nil {
		t.Fatal(err)
	}

	_, compressed, err := s.CompactIfNeeded(context.Background(), DeriveOptions{IncludeSystemPrompt: true}, CompactPolicy{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if compressed {
		t.Fatal("零值策略不应触发压缩")
	}
}

// 估算函数单调：内容越长 token 越多，且空序列为 0。
func TestEstimateTokensMonotonic(t *testing.T) {
	if got := EstimateTokens(nil); got != 0 {
		t.Fatalf("空序列应估算为 0，实际 %d", got)
	}
	short := EstimateTokens([]schema.Message{{Role: schema.RoleUser, Content: "hi"}})
	long := EstimateTokens([]schema.Message{{Role: schema.RoleUser, Content: "这是一段明显更长的内容，用来验证估算随长度增长"}})
	if long <= short {
		t.Fatalf("更长的内容估算应更大: short=%d long=%d", short, long)
	}
}

// 注入的 TokenCounter 决定触发阈值与 before/after：真实 tokenizer 由此接入，无需改内核。
func TestCompactIfNeededUsesInjectedCounter(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	s, err := Start(path, "s", dir, "m")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.AppendSystemPrompt("SYS"); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendTurnStart(1); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendUserMessage("任务"); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendAssistantMessage(schema.Message{
		Role: schema.RoleAssistant, Content: "第一步",
		ToolCalls: []schema.ToolCall{{ID: "a", Name: "read_file", Arguments: json.RawMessage(`{}`)}},
	}, PhaseAction); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendToolResult(schema.ToolResult{ToolCallID: "a", Output: "第一步结果"}, "read_file", 1); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendTurnEnd(1, ReasonContinue); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendTurnStart(2); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendAssistantMessage(schema.Message{Role: schema.RoleAssistant, Content: "完成"}, PhaseAction); err != nil {
		t.Fatal(err)
	}

	// 固定返回 1000 的计数器：字符近似远小于此，用它证明计量确实走了注入的实现。
	counter := func([]schema.Message) int { return 1000 }
	_, compressed, err := s.CompactIfNeeded(context.Background(),
		DeriveOptions{IncludeSystemPrompt: true},
		CompactPolicy{TriggerTokens: 10, RetainTurns: 1}, nil, counter)
	if err != nil {
		t.Fatal(err)
	}
	if !compressed {
		t.Fatal("注入计数器估算 1000 > 阈值 10，应触发压缩")
	}

	events, err := Read(path)
	if err != nil {
		t.Fatal(err)
	}
	var got *ContextCompacted
	for _, ev := range events {
		if ev.Type != TypeContextCompacted {
			continue
		}
		var d ContextCompacted
		if err := ev.Decode(&d); err != nil {
			t.Fatal(err)
		}
		got = &d
	}
	if got == nil {
		t.Fatal("缺少 context/compacted 事件")
	}
	if got.BeforeTokens != 1000 || got.AfterTokens != 1000 {
		t.Fatalf("before/after = %d/%d，期望 1000/1000（应由注入计数器决定）", got.BeforeTokens, got.AfterTokens)
	}
}

// newLongFirstTurnSession 建一个两轮的会话：第一轮内容很长（压缩时会被丢弃），第二轮收尾。
func newLongFirstTurnSession(t *testing.T) *Session {
	t.Helper()
	dir := t.TempDir()
	s, err := Start(filepath.Join(dir, "s.jsonl"), "s", dir, "m")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.AppendSystemPrompt("SYS"))
	must(s.AppendTurnStart(1))
	must(s.AppendUserMessage("任务"))
	must(s.AppendAssistantMessage(schema.Message{
		Role: schema.RoleAssistant, Content: strings.Repeat("早期长篇内容", 50),
	}, PhaseAction))
	must(s.AppendTurnEnd(1, ReasonContinue))
	must(s.AppendTurnStart(2))
	must(s.AppendAssistantMessage(schema.Message{Role: schema.RoleAssistant, Content: "完成"}, PhaseAction))
	return s
}

// 摘要式压缩：summarizer 返回一段短摘要时，摘要写进 context/compacted 并注入模型输入，
// 重放结果与压缩时一致（I1 延伸）。
func TestCompactIfNeededUsesSummary(t *testing.T) {
	s := newLongFirstTurnSession(t)
	opts := DeriveOptions{IncludeSystemPrompt: true}
	summarizer := func(context.Context, []schema.Message) (string, error) {
		return "早期定了用 result.txt", nil
	}

	msgs, compressed, err := s.CompactIfNeeded(context.Background(), opts, CompactPolicy{TriggerTokens: 1, RetainTurns: 1}, summarizer, nil)
	if err != nil {
		t.Fatalf("CompactIfNeeded: %v", err)
	}
	if !compressed {
		t.Fatal("阈值极低时应触发压缩")
	}
	// 摘要作为一条消息出现在 system 之后。
	if len(msgs) < 2 || msgs[1].Content != summaryPrefix+"早期定了用 result.txt" {
		t.Fatalf("摘要未注入: %#v", msgs)
	}
	// 事件里带 summary。
	events, err := Read(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	var last ContextCompacted
	for _, ev := range events {
		if ev.Type == TypeContextCompacted {
			if err := ev.Decode(&last); err != nil {
				t.Fatal(err)
			}
		}
	}
	if last.Summary != "早期定了用 result.txt" {
		t.Fatalf("事件 summary = %q，期望摘要正文", last.Summary)
	}
	// 重放一致。
	replay, err := s.Messages(opts)
	if err != nil {
		t.Fatalf("重读派生: %v", err)
	}
	if !reflect.DeepEqual(replay, msgs) {
		t.Fatalf("摘要压缩后可重建性被破坏：\n重放=%v\n压缩=%v", replay, msgs)
	}
}

// 摘要失败降级：summarizer 报错时退回纯丢弃，context/compacted 不带 summary，任务不崩。
func TestCompactIfNeededDegradesWhenSummaryFails(t *testing.T) {
	s := newLongFirstTurnSession(t)
	opts := DeriveOptions{IncludeSystemPrompt: true}
	summarizer := func(context.Context, []schema.Message) (string, error) {
		return "", errors.New("模型超时")
	}

	msgs, compressed, err := s.CompactIfNeeded(context.Background(), opts, CompactPolicy{TriggerTokens: 1, RetainTurns: 1}, summarizer, nil)
	if err != nil {
		t.Fatalf("摘要失败不应让压缩失败: %v", err)
	}
	if !compressed {
		t.Fatal("应触发压缩")
	}
	for _, m := range msgs {
		if strings.HasPrefix(m.Content, summaryPrefix) {
			t.Fatalf("摘要失败却注入了摘要: %#v", msgs)
		}
	}
	events, err := Read(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	var last ContextCompacted
	for _, ev := range events {
		if ev.Type == TypeContextCompacted {
			if err := ev.Decode(&last); err != nil {
				t.Fatal(err)
			}
		}
	}
	if last.Summary != "" {
		t.Fatalf("降级后事件仍带 summary: %q", last.Summary)
	}
}

// 摘要不比它替代的内容短时，退回纯丢弃：压缩不能让上下文变大。
func TestCompactIfNeededSkipsOversizedSummary(t *testing.T) {
	dir := t.TempDir()
	s, err := Start(filepath.Join(dir, "s.jsonl"), "s", dir, "m")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, err := range []error{
		s.AppendSystemPrompt("SYS"),
		s.AppendTurnStart(1),
		s.AppendUserMessage("任务"),
		s.AppendAssistantMessage(schema.Message{Role: schema.RoleAssistant, Content: "短"}, PhaseAction),
		s.AppendTurnEnd(1, ReasonContinue),
		s.AppendTurnStart(2),
		s.AppendAssistantMessage(schema.Message{Role: schema.RoleAssistant, Content: "完成"}, PhaseAction),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}

	opts := DeriveOptions{IncludeSystemPrompt: true}
	// 摘要比被丢弃的「短」长得多，应被拒绝。
	summarizer := func(context.Context, []schema.Message) (string, error) {
		return strings.Repeat("很长的摘要", 50), nil
	}
	msgs, compressed, err := s.CompactIfNeeded(context.Background(), opts, CompactPolicy{TriggerTokens: 1, RetainTurns: 1}, summarizer, nil)
	if err != nil {
		t.Fatalf("CompactIfNeeded: %v", err)
	}
	if !compressed {
		t.Fatal("应触发压缩")
	}
	for _, m := range msgs {
		if strings.HasPrefix(m.Content, summaryPrefix) {
			t.Fatalf("超长摘要未被拒绝: %#v", msgs)
		}
	}
}
