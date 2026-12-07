package run

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/session"
)

func usageEvent(t *testing.T, usage *session.Usage) session.Event {
	t.Helper()
	raw, err := json.Marshal(session.AssistantMessage{Phase: session.PhaseAction, Usage: usage})
	if err != nil {
		t.Fatal(err)
	}
	return session.Event{Type: session.TypeAssistantMessage, Data: raw}
}

func TestRecordedUsageUnknownZeroAndCumulativeEndIgnored(t *testing.T) {
	var a UsageAccumulator
	if err := a.Add(usageEvent(t, nil)); err != nil {
		t.Fatal(err)
	}
	unknown, err := a.Snapshot()
	if err != nil || unknown.Completeness != "unknown" || unknown.PromptTokens != nil || unknown.CompletionTokens != nil {
		t.Fatal(unknown, err)
	}
	if err := a.Add(usageEvent(t, &session.Usage{})); err != nil {
		t.Fatal(err)
	}
	zero, err := a.Snapshot()
	if err != nil || zero.Completeness != "partial" || *zero.PromptTokens != 0 || *zero.CompletionTokens != 0 {
		t.Fatal(zero, err)
	}
	for _, u := range []session.Usage{{PromptTokens: 10, CompletionTokens: 3}, {PromptTokens: 7, CompletionTokens: 2}} {
		var perRun UsageAccumulator
		if err := perRun.Add(usageEvent(t, &u)); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(session.SessionEnd{Usage: session.Usage{PromptTokens: 17, CompletionTokens: 5}})
		if err := perRun.Add(session.Event{Type: session.TypeSessionEnd, Data: raw}); err != nil {
			t.Fatal(err)
		}
		got, err := perRun.Snapshot()
		if err != nil || *got.PromptTokens != int64(u.PromptTokens) || *got.CompletionTokens != int64(u.CompletionTokens) {
			t.Fatal(got, err)
		}
		// Snapshot pointers belong to the caller, not the accumulator.
		*got.PromptTokens = 0
		again, _ := perRun.Snapshot()
		if *again.PromptTokens != int64(u.PromptTokens) {
			t.Fatal("snapshot mutated projection")
		}
	}
}

func TestRecordedUsageRejectsNegativeOverflowAndBrokenJSON(t *testing.T) {
	cases := []session.Usage{{PromptTokens: -1}, {CompletionTokens: -1}}
	if int64(math.MaxInt) > maxPublicTokens {
		cases = append(cases, session.Usage{PromptTokens: math.MaxInt}, session.Usage{CompletionTokens: math.MaxInt})
	}
	for _, u := range cases {
		var a UsageAccumulator
		if err := a.Add(usageEvent(t, &u)); err == nil {
			t.Fatal("invalid usage accepted", u)
		}
		if _, err := a.Snapshot(); err == nil {
			t.Fatal("data error became an unknown/zero snapshot")
		}
	}
	var a UsageAccumulator
	if err := a.Add(session.Event{Type: session.TypeAssistantMessage, Data: json.RawMessage(`{"usage":`)}); err == nil {
		t.Fatal("malformed usage accepted")
	}
	var b UsageAccumulator
	b.prompt = maxPublicTokens // Derived-prefix fixture, portable to 32-bit Go.
	if err := b.Add(usageEvent(t, &session.Usage{PromptTokens: 1})); err == nil {
		t.Fatal("cross-event overflow accepted")
	}
}
