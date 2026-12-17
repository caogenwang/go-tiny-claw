package session

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

func TestVerificationScopedFeedbackAndConflict(t *testing.T) {
	dir := t.TempDir()
	s, err := Start(filepath.Join(dir, "s.jsonl"), "s", dir, "m")
	requireOK(t, err)
	defer s.Close()
	requireOK(t, s.AppendMeasuredTurn(1, true, nil, "first"))
	requireOK(t, s.AppendUserMessage("task"))
	requireOK(t, s.AppendAssistantMessage(schema.Message{Content: "candidate"}, PhaseAction))
	v := Verification{Kind: "json", Status: Failed, Code: "missing_field", Field: "private_field", ActionSeq: s.Sequence()}
	if !errors.Is(s.CheckpointVerification(1, ReasonModelStopped, v), ErrCorrupt) {
		t.Fatal("failed candidate marked complete")
	}
	forged := Verification{Kind: "png", Status: Passed, Code: "ok", ActionSeq: v.ActionSeq, SourceSeq: v.ActionSeq - 1}
	if !errors.Is(s.CheckpointVerification(1, ReasonModelStopped, forged), ErrCorrupt) {
		t.Fatal("accepted user input as image receipt")
	}
	requireOK(t, s.CheckpointVerification(1, ReasonContinue, v))
	requireOK(t, s.AppendTurnStart(2))
	events, err := s.Events(t.Context())
	requireOK(t, err)
	opts := DeriveOptions{RestoreTask: true, MaxMessages: 1}
	check := func(messages []schema.Message, want bool) {
		t.Helper()
		raw, err := json.Marshal(messages)
		requireOK(t, err)
		if strings.Contains(string(raw), "private_field") != want {
			t.Fatal(string(raw))
		}
	}
	active, err := deriveAfterDrop(events, opts, []int64{v.ActionSeq}, "summary")
	requireOK(t, err)
	check(active, true)
	summary, err := droppedMessages(events, []int64{v.ActionSeq})
	requireOK(t, err)
	check(summary, false)
	requireOK(t, s.AppendAssistantMessage(schema.Message{Content: `{}`}, PhaseAction))
	requireOK(t, s.CheckpointTurn(2, ReasonError))
	_, err = s.AppendSessionEnd(ReasonError)
	requireOK(t, err)
	requireOK(t, s.AppendMeasuredTurn(3, true, nil, "next"))
	later, err := s.Messages(opts)
	requireOK(t, err)
	check(later, false)
	requireOK(t, s.AppendAssistantMessage(schema.Message{Content: "answer"}, PhaseAction))
	v.ActionSeq = s.Sequence()
	requireOK(t, s.AppendUserMessage("changed"))
	if err := s.CheckpointVerification(3, ReasonContinue, v); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if err := s.CheckpointTurn(3, ReasonError); !errors.Is(err, ErrConflict) {
		t.Fatal("conflicting prefix retried", err)
	}
}
