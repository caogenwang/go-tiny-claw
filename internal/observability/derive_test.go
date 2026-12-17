package observability

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// event 构造一条带正确 Data 的事件，模拟日志里的一行。
func event(t *testing.T, seq int64, typ string, ts time.Time, data any) session.Event {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatalf("序列化 %s 事件: %v", typ, err)
	}
	return session.Event{Seq: seq, Type: typ, TS: ts, Data: raw}
}

// fixture 是一段固定的事件序列：两轮，第一轮成功调用一个工具，第二轮模型调用超时。
// 所有时间戳都是确定的，派生结果因此可逐字段断言。
func fixture(t *testing.T) []session.Event {
	t.Helper()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

	return []session.Event{
		event(t, 1, session.TypeSessionStart, at(0), session.SessionStart{ID: "s1", WorkDir: "/w", Model: "glm-4.5-air"}),
		event(t, 2, session.TypeSystemPrompt, at(1), session.SystemPrompt{Content: "sys", Hash: "h"}),
		event(t, 3, session.TypeTurnStart, at(2), session.TurnStart{Turn: 1}),
		event(t, 4, session.TypeUserMessage, at(3), session.UserMessage{Content: "do it"}),
		event(t, 5, session.TypeAssistantMessage, at(13), session.AssistantMessage{
			Phase:   session.PhaseAction,
			Content: "",
			ToolCalls: []session.Call{
				{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{"path":"a"}`)},
			},
			Usage: &session.Usage{PromptTokens: 100, CompletionTokens: 50},
		}),
		event(t, 6, session.TypeToolResult, at(43), session.ToolResult{
			CallID: "c1", Name: "read_file", Output: "ok", DurationMS: 30,
		}),
		event(t, 7, session.TypeTurnEnd, at(44), session.TurnEnd{Turn: 1, Reason: session.ReasonContinue}),
		event(t, 8, session.TypeTurnStart, at(45), session.TurnStart{Turn: 2}),
		event(t, 9, session.TypeAssistantError, at(55), session.AssistantError{
			Turn: 2, Phase: session.PhaseAction, ErrorKind: errkind.Timeout, Error: "deadline",
		}),
		event(t, 10, session.TypeTurnEnd, at(56), session.TurnEnd{Turn: 2, Reason: session.ReasonError}),
		event(t, 11, session.TypeSessionEnd, at(57), session.SessionEnd{
			Reason: session.ReasonError,
			Usage:  session.Usage{PromptTokens: 100, CompletionTokens: 50},
		}),
	}
}

// I8：指标从事件算出，与事件里的事实一致，不依赖任何内存计数器。
func TestDeriveMetricsFromEvents(t *testing.T) {
	m := DeriveMetrics(fixture(t), "glm-4.5-air")

	if m.ModelCalls != 2 {
		t.Fatalf("模型调用 = %d，期望 2（一条回复 + 一条错误）", m.ModelCalls)
	}
	if m.PromptTokens != 100 || m.CompletionTokens != 50 {
		t.Fatalf("token = %d/%d，期望 100/50", m.PromptTokens, m.CompletionTokens)
	}
	if m.ToolCalls != 1 || m.ToolErrors != 0 || m.ToolDurationMs != 30 {
		t.Fatalf("工具 = %d 次 / %d 错 / %dms，期望 1/0/30", m.ToolCalls, m.ToolErrors, m.ToolDurationMs)
	}
	if m.Turns != 2 {
		t.Fatalf("轮数 = %d，期望 2", m.Turns)
	}
	if m.EndReason != session.ReasonError {
		t.Fatalf("结束原因 = %q，期望 %q", m.EndReason, session.ReasonError)
	}
	if m.DurationMs != 57 {
		t.Fatalf("墙钟时长 = %dms，期望 57ms（首末事件之差）", m.DurationMs)
	}
	wantCost := (100*0.15 + 50*0.15) / 1000000.0
	if math.Abs(m.Cost-wantCost) > 1e-12 {
		t.Fatalf("金额 = %v，期望 %v", m.Cost, wantCost)
	}
}

func TestTraceOmitsTaskCheckpoint(t *testing.T) {
	events := fixture(t)
	events[6] = event(t, 7, session.TypeTurnEnd, events[6].TS, session.TurnEnd{
		Turn: 1, Reason: session.ReasonContinue,
		Checkpoint: &session.TaskCheckpoint{Version: 1, RunID: "run", Goal: "private-checkpoint-marker"},
	})
	raw, err := json.Marshal(DeriveTrace(events))
	if err != nil || strings.Contains(string(raw), "private-checkpoint-marker") {
		t.Fatal("trace exposed checkpoint or failed to encode", err)
	}
}

// I8：trace 从事件派生，区间与事件时间戳一致；手工埋点已删除。
func TestDeriveTraceFromEvents(t *testing.T) {
	root := DeriveTrace(fixture(t))

	if root.Name != "Session" {
		t.Fatalf("根 Span = %q，期望 Session", root.Name)
	}
	if root.DurationMs != 57 {
		t.Fatalf("根 Span 时长 = %dms，期望 57ms", root.DurationMs)
	}
	if len(root.Children) != 2 {
		t.Fatalf("Turn Span 数 = %d，期望 2", len(root.Children))
	}

	turn1, turn2 := root.Children[0], root.Children[1]
	if turn1.Name != "Turn-1" || turn1.DurationMs != 42 { // 44-2
		t.Fatalf("Turn-1 = %s / %dms，期望 Turn-1 / 42ms", turn1.Name, turn1.DurationMs)
	}
	if turn2.Name != "Turn-2" || turn2.DurationMs != 11 { // 56-45
		t.Fatalf("Turn-2 = %s / %dms，期望 Turn-2 / 11ms", turn2.Name, turn2.DurationMs)
	}

	// 第一轮：LLM.Action 紧接 user/message（3ms→13ms），Tool.read_file 自带 30ms。
	if len(turn1.Children) != 2 {
		t.Fatalf("Turn-1 子 Span 数 = %d，期望 2", len(turn1.Children))
	}
	act, tool := turn1.Children[0], turn1.Children[1]
	if act.Name != "LLM.Action" || act.DurationMs != 10 { // 13-3
		t.Fatalf("LLM.Action = %s / %dms，期望 LLM.Action / 10ms", act.Name, act.DurationMs)
	}
	if tool.Name != "Tool.read_file" || tool.DurationMs != 30 {
		t.Fatalf("Tool.read_file = %s / %dms，期望 Tool.read_file / 30ms", tool.Name, tool.DurationMs)
	}

	// 第二轮：模型调用失败，Span 记下 error_kind。
	if len(turn2.Children) != 1 {
		t.Fatalf("Turn-2 子 Span 数 = %d，期望 1", len(turn2.Children))
	}
	errSpan := turn2.Children[0]
	if errSpan.Name != "LLM.Action" || errSpan.DurationMs != 10 { // 55-45
		t.Fatalf("失败 Span = %s / %dms，期望 LLM.Action / 10ms", errSpan.Name, errSpan.DurationMs)
	}
	if errSpan.Attributes["error_kind"] != string(errkind.Timeout) {
		t.Fatalf("error_kind = %v，期望 %q", errSpan.Attributes["error_kind"], errkind.Timeout)
	}
}

// TestEnrichWithMetrics 验证指标注入 trace 的 attributes 后导出的 JSON 自包含四类指标。
func TestEnrichWithMetrics(t *testing.T) {
	root := &Span{Name: "Session", Attributes: map[string]interface{}{"session_id": "s1"}}
	m := Metrics{
		Turns:            5,
		ToolCalls:        12,
		ToolErrors:       2,
		ToolDurationMs:   3400,
		PromptTokens:     1000,
		CompletionTokens: 500,
		Cost:             0.0015,
		EndReason:        "done",
	}
	EnrichWithMetrics(root, m)
	attrs := root.Attributes

	if attrs["turns"] != 5 {
		t.Errorf("turns = %v, want 5", attrs["turns"])
	}
	if attrs["tool_calls"] != 12 {
		t.Errorf("tool_calls = %v, want 12", attrs["tool_calls"])
	}
	if attrs["tool_errors"] != 2 {
		t.Errorf("tool_errors = %v, want 2", attrs["tool_errors"])
	}
	rate := attrs["tool_error_rate"].(float64)
	want := 2.0 / 12.0
	if math.Abs(rate-want) > 1e-9 {
		t.Errorf("tool_error_rate = %v, want %v", rate, want)
	}
	if attrs["prompt_tokens"] != 1000 {
		t.Errorf("prompt_tokens = %v, want 1000", attrs["prompt_tokens"])
	}
	if attrs["completion_tokens"] != 500 {
		t.Errorf("completion_tokens = %v, want 500", attrs["completion_tokens"])
	}
	if attrs["cost_cny"] != 0.0015 {
		t.Errorf("cost_cny = %v, want 0.0015", attrs["cost_cny"])
	}
	if attrs["end_reason"] != "done" {
		t.Errorf("end_reason = %v, want done", attrs["end_reason"])
	}
}

// TestBudgetAlert 验证预算预警：超轮次或超 token 返回非空警告。
func TestBudgetAlert(t *testing.T) {
	tests := []struct {
		name string
		m    Metrics
		want int // 警告条数
	}{
		{"正常范围", Metrics{Turns: 10, PromptTokens: 20000, CompletionTokens: 10000}, 0},
		{"超轮次", Metrics{Turns: 25, PromptTokens: 10000, CompletionTokens: 5000}, 1},
		{"超 token", Metrics{Turns: 10, PromptTokens: 30000, CompletionTokens: 25000}, 1},
		{"双超", Metrics{Turns: 25, PromptTokens: 30000, CompletionTokens: 25000}, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			warns := BudgetAlert(tt.m)
			if len(warns) != tt.want {
				t.Errorf("警告数 = %d, want %d: %v", len(warns), tt.want, warns)
			}
		})
	}
}
