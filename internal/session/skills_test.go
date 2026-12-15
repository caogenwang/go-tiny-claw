package session

import (
	"strings"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/skills"
)

func TestSkillCompactionAndRunBoundary(t *testing.T) {
	var ev events
	ev.add(TypeTurnStart, TurnStart{Turn: 1, RunStart: true})
	ev.add(TypeAssistantMessage, AssistantMessage{ToolCalls: []Call{call("l", "load_skill")}})
	ev.add(TypeToolResult, ToolResult{CallID: "l", Name: "load_skill", Output: "OLD-BODY", Skills: []skills.Binding{{ID: "system:a", Mode: skills.Model}}})
	ev.add(TypeTurnStart, TurnStart{Turn: 2})
	ev.add(TypeUserMessage, UserMessage{Content: "inbox"})
	dropped := PlanDropped(ev, 1)
	if len(dropped) != 2 {
		t.Fatal(dropped)
	}
	summary, err := droppedMessages(ev, dropped)
	if err != nil || len(summary) != 2 || strings.Contains(summary[1].Content, "OLD-BODY") {
		t.Fatal(summary, err)
	}
	ev.add(TypeContextCompacted, ContextCompacted{Dropped: dropped})
	msgs, err := DeriveMessages(ev, DeriveOptions{MaxMessages: 1})
	if err != nil || len(msgs) != 2 || msgs[0].ToolCallID != "" || !strings.Contains(msgs[0].Content, "OLD-BODY") || msgs[1].Content != "inbox" {
		t.Fatal(msgs, err)
	}
	ev.add(TypeTurnStart, TurnStart{Turn: 3, RunStart: true})
	msgs, err = DeriveMessages(ev, DeriveOptions{})
	if err != nil || len(msgs) != 1 || msgs[0].Content != "inbox" {
		t.Fatal(msgs, err)
	}
}

func TestLegacySkillReplay(t *testing.T) {
	var ev events
	ev.add(TypeAssistantMessage, AssistantMessage{ToolCalls: []Call{call("l", "load_skill")}})
	ev.add(TypeToolResult, ToolResult{CallID: "l", Name: "load_skill", Output: "legacy body"})
	msgs, err := DeriveMessages(ev, DeriveOptions{})
	if err != nil || msgs[1].Content != "legacy body" {
		t.Fatal(msgs, err)
	}
	ev.add(TypeTurnStart, TurnStart{Turn: 2, RunStart: true})
	msgs, err = DeriveMessages(ev, DeriveOptions{})
	if err != nil || msgs[1].Content == "legacy body" || msgs[1].ToolCallID != "l" {
		t.Fatal(msgs, err)
	}
}
