package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

// events 是构造事件序列的测试辅助，序号自动连续。
type events []Event

func (e *events) add(typ string, data any) *events {
	payload, err := json.Marshal(data)
	if err != nil {
		panic(err)
	}
	*e = append(*e, Event{Seq: int64(len(*e) + 1), Type: typ, Data: payload})
	return e
}

func msg(role schema.Role, content string, callID string) schema.Message {
	return schema.Message{Role: role, Content: content, ToolCallID: callID}
}

func call(id, name string) Call {
	return Call{ID: id, Name: name, Arguments: json.RawMessage(`{}`)}
}

// TestDeriveMessagesGolden 是 I1 的黄金用例：固定事件序列 → 固定消息序列。
// 注意 tool/result 的落盘顺序（b 先于 a）与派生顺序（按 tool_calls 的 a、b）不同。
func TestDeriveMessagesGolden(t *testing.T) {
	var ev events
	ev.add(TypeSessionStart, SessionStart{ID: "s1", WorkDir: "/tmp", Model: "m", FormatVersion: FormatVersion})
	ev.add(TypeSystemPrompt, SystemPrompt{Content: "SYS", Hash: "h"})
	ev.add(TypeTurnStart, TurnStart{Turn: 1})
	ev.add(TypeUserMessage, UserMessage{Content: "做点事"})
	ev.add(TypeAssistantMessage, AssistantMessage{
		Content:   "我看看",
		ToolCalls: []Call{call("a", "read_file"), call("b", "bash")},
	})
	ev.add(TypeToolResult, ToolResult{CallID: "b", Name: "bash", Output: "b-out"})
	ev.add(TypeToolResult, ToolResult{CallID: "a", Name: "read_file", Output: "a-out"})
	ev.add(TypeTurnStart, TurnStart{Turn: 2})
	ev.add(TypeAssistantMessage, AssistantMessage{Content: "完成"})
	ev.add(TypeTurnEnd, TurnEnd{Turn: 2, Reason: ReasonModelStopped})
	ev.add(TypeSessionEnd, SessionEnd{Reason: ReasonModelStopped})

	got, err := DeriveMessages(ev, DeriveOptions{IncludeSystemPrompt: true})
	if err != nil {
		t.Fatalf("DeriveMessages: %v", err)
	}

	want := []schema.Message{
		{Role: schema.RoleSystem, Content: "SYS"},
		msg(schema.RoleUser, "做点事", ""),
		{
			Role:    schema.RoleAssistant,
			Content: "我看看",
			ToolCalls: []schema.ToolCall{
				{ID: "a", Name: "read_file", Arguments: json.RawMessage(`{}`)},
				{ID: "b", Name: "bash", Arguments: json.RawMessage(`{}`)},
			},
		},
		msg(schema.RoleUser, "a-out", "a"),
		msg(schema.RoleUser, "b-out", "b"),
		{Role: schema.RoleAssistant, Content: "完成"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("派生结果不符\n got: %#v\nwant: %#v", got, want)
	}
}

// TestDeriveMessagesMissingResult 缺结果不能被伪装成工具未执行或成功返回空；
// 对非幂等操作，模型必须先核实不确定的副作用状态再规划重试。
func TestDeriveMessagesMissingResult(t *testing.T) {
	var ev events
	ev.add(TypeUserMessage, UserMessage{Content: "go"})
	ev.add(TypeAssistantMessage, AssistantMessage{
		Content:   "",
		ToolCalls: []Call{call("a", "bash"), call("b", "bash")},
	})
	ev.add(TypeToolResult, ToolResult{CallID: "a", Name: "bash", Output: "ok"})

	got, err := DeriveMessages(ev, DeriveOptions{})
	if err != nil {
		t.Fatalf("DeriveMessages: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("消息条数 = %d，期望 4: %#v", len(got), got)
	}
	if got[3].ToolCallID != "b" || got[3].Content != unexecutedOutput || !strings.Contains(got[3].Content, "副作用状态未知") || strings.Contains(got[3].Content, "工具未执行") {
		t.Fatalf("缺失结果没有明确表示执行状态未知: %#v", got[3])
	}
}

// TestDeriveMessagesOrphanResult 没有对应调用的结果必须报错：它说明日志写错了。
func TestDeriveMessagesOrphanResult(t *testing.T) {
	var ev events
	ev.add(TypeUserMessage, UserMessage{Content: "go"})
	ev.add(TypeToolResult, ToolResult{CallID: "ghost", Name: "bash", Output: "?"})

	_, err := DeriveMessages(ev, DeriveOptions{})
	if err == nil || !strings.Contains(err.Error(), "ghost") {
		t.Fatalf("孤儿结果未报错: %v", err)
	}
}

// TestDeriveMessagesDuplicateResult 同一调用出现两条结果同样说明日志写错了。
func TestDeriveMessagesDuplicateResult(t *testing.T) {
	var ev events
	ev.add(TypeAssistantMessage, AssistantMessage{Content: "", ToolCalls: []Call{call("a", "bash")}})
	ev.add(TypeToolResult, ToolResult{CallID: "a", Name: "bash", Output: "1"})
	ev.add(TypeToolResult, ToolResult{CallID: "a", Name: "bash", Output: "2"})

	_, err := DeriveMessages(ev, DeriveOptions{})
	if err == nil || !strings.Contains(err.Error(), "重复") {
		t.Fatalf("重复结果未报错: %v", err)
	}
}

// TestDeriveMessagesUnknownType 未知事件必须报错，不能静默跳过。
func TestDeriveMessagesUnknownType(t *testing.T) {
	var ev events
	ev.add("tool/call", map[string]string{"id": "a"})

	_, err := DeriveMessages(ev, DeriveOptions{})
	if err == nil || !strings.Contains(err.Error(), "tool/call") {
		t.Fatalf("未知事件未报错: %v", err)
	}
}

// TestDeriveMessagesCompacted context/compacted 声明的序号在重放时被跳过，
// 这样重放得到的就是压缩后实际发给模型的那份上下文。
func TestDeriveMessagesCompacted(t *testing.T) {
	var ev events
	ev.add(TypeSystemPrompt, SystemPrompt{Content: "SYS"})
	ev.add(TypeUserMessage, UserMessage{Content: "旧问题"})                                                 // 2
	ev.add(TypeAssistantMessage, AssistantMessage{Content: "旧回答", ToolCalls: []Call{call("a", "bash")}}) // 3
	ev.add(TypeToolResult, ToolResult{CallID: "a", Name: "bash", Output: "旧结果"})                         // 4
	ev.add(TypeUserMessage, UserMessage{Content: "新问题"})                                                 // 5
	ev.add(TypeContextCompacted, ContextCompacted{BeforeTokens: 100, AfterTokens: 10, Dropped: []int64{2, 3, 4}})

	got, err := DeriveMessages(ev, DeriveOptions{IncludeSystemPrompt: true})
	if err != nil {
		t.Fatalf("DeriveMessages: %v", err)
	}
	want := []schema.Message{
		{Role: schema.RoleSystem, Content: "SYS"},
		msg(schema.RoleUser, "新问题", ""),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("压缩后派生结果不符\n got: %#v\nwant: %#v", got, want)
	}
}

// 摘要注入：context/compacted 带 summary 时，摘要作为一条 user 消息插在最前面
// （system 之后、保留轮之前），替代被丢弃的旧内容。它同样是模型可见输入，必须可重建。
func TestDeriveMessagesSummaryInjected(t *testing.T) {
	var ev events
	ev.add(TypeSystemPrompt, SystemPrompt{Content: "SYS"})
	ev.add(TypeUserMessage, UserMessage{Content: "旧问题"})                                                 // 2
	ev.add(TypeAssistantMessage, AssistantMessage{Content: "旧回答", ToolCalls: []Call{call("a", "bash")}}) // 3
	ev.add(TypeToolResult, ToolResult{CallID: "a", Name: "bash", Output: "旧结果"})                         // 4
	ev.add(TypeUserMessage, UserMessage{Content: "新问题"})                                                 // 5
	ev.add(TypeContextCompacted, ContextCompacted{
		BeforeTokens: 100, AfterTokens: 10, Dropped: []int64{2, 3, 4}, Summary: "第 2 轮定了用 result.txt",
	})

	got, err := DeriveMessages(ev, DeriveOptions{IncludeSystemPrompt: true})
	if err != nil {
		t.Fatalf("DeriveMessages: %v", err)
	}
	want := []schema.Message{
		{Role: schema.RoleSystem, Content: "SYS"},
		msg(schema.RoleUser, summaryPrefix+"第 2 轮定了用 result.txt", ""),
		msg(schema.RoleUser, "新问题", ""),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("摘要注入结果不符\n got: %#v\nwant: %#v", got, want)
	}
}

// 摘要不受窗口裁剪影响：它代表被丢弃的旧对话，必须留在模型输入里。
func TestDeriveMessagesSummarySurvivesWindow(t *testing.T) {
	var ev events
	ev.add(TypeUserMessage, UserMessage{Content: "u1"})           // 1 丢弃
	ev.add(TypeAssistantMessage, AssistantMessage{Content: "a1"}) // 2 丢弃
	ev.add(TypeUserMessage, UserMessage{Content: "u2"})           // 3 被窗口裁掉
	ev.add(TypeAssistantMessage, AssistantMessage{Content: "a2"}) // 4 被窗口裁掉
	ev.add(TypeUserMessage, UserMessage{Content: "u3"})           // 5 保留
	ev.add(TypeAssistantMessage, AssistantMessage{Content: "a3"}) // 6 保留
	ev.add(TypeContextCompacted, ContextCompacted{Dropped: []int64{1, 2}, Summary: "早期结论"})

	got, err := DeriveMessages(ev, DeriveOptions{MaxMessages: 2})
	if err != nil {
		t.Fatalf("DeriveMessages: %v", err)
	}
	// 窗口只保留最后两条 u3、a3，但摘要仍要出现在最前面。
	want := []schema.Message{
		msg(schema.RoleUser, summaryPrefix+"早期结论", ""),
		msg(schema.RoleUser, "u3", ""),
		{Role: schema.RoleAssistant, Content: "a3"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("摘要被窗口裁掉或位置错误\n got: %#v\nwant: %#v", got, want)
	}
}

// TestDeriveMessagesWindow 窗口裁剪要修好头部的协议断裂。
func TestDeriveMessagesWindow(t *testing.T) {
	var ev events
	ev.add(TypeUserMessage, UserMessage{Content: "u1"})
	ev.add(TypeAssistantMessage, AssistantMessage{Content: "a1", ToolCalls: []Call{call("a", "bash")}})
	ev.add(TypeToolResult, ToolResult{CallID: "a", Name: "bash", Output: "r1"})
	ev.add(TypeUserMessage, UserMessage{Content: "u2"})
	ev.add(TypeAssistantMessage, AssistantMessage{Content: "a2"})

	got, err := DeriveMessages(ev, DeriveOptions{MaxMessages: 3})
	if err != nil {
		t.Fatalf("DeriveMessages: %v", err)
	}
	want := []schema.Message{
		msg(schema.RoleUser, "u2", ""),
		{Role: schema.RoleAssistant, Content: "a2"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("窗口裁剪后结果不符\n got: %#v\nwant: %#v", got, want)
	}

	// 首条被裁成 assistant 时补占位 user，否则协议不合法。
	got, err = DeriveMessages(ev, DeriveOptions{MaxMessages: 1})
	if err != nil {
		t.Fatalf("DeriveMessages: %v", err)
	}
	want = []schema.Message{
		msg(schema.RoleUser, dummyUserContent, ""),
		{Role: schema.RoleAssistant, Content: "a2"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("占位 user 未注入\n got: %#v\nwant: %#v", got, want)
	}
}

// TestDeriveMessagesErrorPassthrough 失败结果原样回放。
// 正文必须与当时回给模型的文字逐字节相等，分类只存在于 error_kind。
func TestDeriveMessagesErrorPassthrough(t *testing.T) {
	var ev events
	ev.add(TypeAssistantMessage, AssistantMessage{Content: "", ToolCalls: []Call{call("a", "bash")}})
	ev.add(TypeToolResult, ToolResult{CallID: "a", Name: "bash", Output: "boom", IsError: true, ErrorKind: "exit_code"})

	got, err := DeriveMessages(ev, DeriveOptions{})
	if err != nil {
		t.Fatalf("DeriveMessages: %v", err)
	}
	if want := "boom"; got[1].Content != want {
		t.Fatalf("失败结果内容 = %q，期望 %q", got[1].Content, want)
	}
}

func TestLogAppendRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	l, err := Create(path)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := l.Append(TypeUserMessage, UserMessage{Content: "hello"}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if _, err := l.Append(TypeTurnEnd, TurnEnd{Turn: 1, Reason: ReasonModelStopped}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if got := l.Seq(); got != 2 {
		t.Fatalf("Seq() = %d，期望 2", got)
	}
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	read, err := Read(path)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(read) != 2 || read[0].Seq != 1 || read[1].Seq != 2 {
		t.Fatalf("读回事件不符: %#v", read)
	}
	var um UserMessage
	if err := read[0].Decode(&um); err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if um.Content != "hello" {
		t.Fatalf("读回内容 = %q", um.Content)
	}
}

// TestLogOpenRecoversTail 尾部残片是未确认的写入，重开时截掉，会话继续。
func TestLogOpenRecoversTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	l, err := Create(path)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	for i := 0; i < 3; i++ {
		if _, err := l.Append(TypeTurnStart, TurnStart{Turn: i + 1}); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// 模拟写到一半被 kill -9。
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := f.WriteString(`{"seq":4,"type":"turn/star`); err != nil {
		t.Fatalf("write fragment: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got := reopened.Seq(); got != 3 {
		t.Fatalf("重开后 Seq() = %d，期望 3", got)
	}
	if _, err := reopened.Append(TypeTurnStart, TurnStart{Turn: 4}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	read, err := Read(path)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(read) != 4 {
		t.Fatalf("读回 %d 条，期望 4", len(read))
	}
	for i, ev := range read {
		if ev.Seq != int64(i+1) {
			t.Fatalf("第 %d 条 seq = %d，序号不连续", i, ev.Seq)
		}
	}
}

// TestReadSeqGap 中间断号说明文件被改坏了，读取必须报错而不是照单全收。
func TestReadSeqGap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	content := `{"seq":1,"type":"turn/start","ts":"2026-01-01T00:00:00Z","data":{"turn":1}}` + "\n" +
		`{"seq":3,"type":"turn/start","ts":"2026-01-01T00:00:01Z","data":{"turn":3}}` + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	_, err := Read(path)
	if err == nil || !strings.Contains(err.Error(), "不连续") {
		t.Fatalf("断号未报错: %v", err)
	}
}

// I3：失败结果的 error_kind 必须属于闭集。空值与集外值都是写日志时的 bug，
// 读取时直接报错，不能当成普通失败放过去。
func TestDeriveRejectsInvalidErrorKind(t *testing.T) {
	for _, kind := range []errkind.Kind{"", "boom"} {
		var ev events
		ev.add(TypeAssistantMessage, AssistantMessage{Content: "", ToolCalls: []Call{call("a", "bash")}})
		ev.add(TypeToolResult, ToolResult{CallID: "a", Name: "bash", Output: "x", IsError: true, ErrorKind: kind})

		if _, err := DeriveMessages(ev, DeriveOptions{}); err == nil {
			t.Fatalf("error_kind=%q 未被拒绝", kind)
		}
	}
}

// 成功结果带分类同样是 bug：它会让「失败必有分类」的反面失效。
func TestDeriveRejectsKindOnSuccess(t *testing.T) {
	var ev events
	ev.add(TypeAssistantMessage, AssistantMessage{Content: "", ToolCalls: []Call{call("a", "bash")}})
	ev.add(TypeToolResult, ToolResult{CallID: "a", Name: "bash", Output: "ok", ErrorKind: errkind.ExitCode})

	if _, err := DeriveMessages(ev, DeriveOptions{}); err == nil {
		t.Fatal("成功结果携带 error_kind 未被拒绝")
	}
}

func TestDeriveRejectsInvalidAssistantErrorKind(t *testing.T) {
	var ev events
	ev.add(TypeAssistantError, AssistantError{Turn: 1, Phase: PhaseAction, ErrorKind: "boom", Error: "x"})

	if _, err := DeriveMessages(ev, DeriveOptions{}); err == nil {
		t.Fatal("模型调用失败的非法 error_kind 未被拒绝")
	}
}

// I4：结束原因取自固定取值。「继续」不能当终止原因，
// 写错的 reason 在读取时暴露，而不是被当成一个没见过的字符串放过去。
func TestDeriveRejectsInvalidEndReasons(t *testing.T) {
	cases := []struct {
		name  string
		event func(*events)
	}{
		{"turn/end 未知原因", func(ev *events) { ev.add(TypeTurnEnd, TurnEnd{Turn: 1, Reason: "done"}) }},
		{"session/end 用了 continue", func(ev *events) { ev.add(TypeSessionEnd, SessionEnd{Reason: ReasonContinue}) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var ev events
			tc.event(&ev)
			if _, err := DeriveMessages(ev, DeriveOptions{}); err == nil {
				t.Fatal("非法结束原因未被拒绝")
			}
		})
	}
}

func TestDeriveAcceptsAllEndReasons(t *testing.T) {
	for _, reason := range []string{ReasonModelStopped, ReasonMaxTurns, ReasonError, ReasonBudget} {
		var ev events
		ev.add(TypeTurnEnd, TurnEnd{Turn: 1, Reason: reason})
		ev.add(TypeSessionEnd, SessionEnd{Reason: reason})
		if _, err := DeriveMessages(ev, DeriveOptions{}); err != nil {
			t.Fatalf("%s 被拒绝: %v", reason, err)
		}
	}
}
