package session

import (
	"encoding/json"
	"path/filepath"
	"reflect"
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
	msgs, compressed, err := s.CompactIfNeeded(opts, CompactPolicy{TriggerTokens: 1, RetainTurns: 1})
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

	_, compressed, err := s.CompactIfNeeded(DeriveOptions{IncludeSystemPrompt: true}, CompactPolicy{})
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
