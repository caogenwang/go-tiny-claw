package session

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

func TestTaskCheckpointRoundTripAndResume(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	s, err := Start(path, "checkpoint", t.TempDir(), "model")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AppendMeasuredTurn(1, true, nil, "run-safe-id"); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendUserMessage("goal evidence"); err != nil {
		t.Fatal(err)
	}
	requireOK(t, s.AppendAssistantMessage(schema.Message{ToolCalls: []schema.ToolCall{{ID: "a", Name: "read_file"}}}, PhaseAction))
	requireOK(t, s.AppendToolResult(schema.ToolResult{ToolCallID: "a", Output: strings.Repeat("original-data", 500)}, "read_file", 1))
	checkpoint := TaskCheckpoint{
		Version:     TaskCheckpointVersion,
		RunID:       "run-safe-id",
		Goal:        "produce a report",
		Constraints: []string{"read-only"},
		Facts:       []CheckpointFact{{Text: "the source exists", Evidence: []CheckpointEvidence{{EventSeq: 5}}}},
		Assumptions: []string{"the source is current"},
		Completed:   []string{"inspected the source"},
		Blocked:     "",
		NextSteps:   []string{"verify freshness"},
	}
	requireOK(t, s.AppendTurnCheckpoint(1, ReasonContinue, checkpoint))
	requireOK(t, s.AppendTurnStart(2))
	window, err := s.Messages(DeriveOptions{MaxMessages: 1, RestoreTask: true})
	requireOK(t, err)
	if len(window) == 0 || !strings.Contains(window[0].Content, checkpoint.Goal) {
		t.Fatal("lost checkpoint after window cut")
	}
	msgs, compacted, err := s.CompactIfNeeded(t.Context(), DeriveOptions{RestoreTask: true}, CompactPolicy{TriggerTokens: 1, RetainTurns: 1}, nil, nil)
	requireOK(t, err)
	if !compacted || len(msgs) == 0 || !strings.Contains(msgs[0].Content, checkpoint.Assumptions[0]) {
		t.Fatal("checkpoint missing from compacted context", msgs)
	}
	for _, m := range msgs {
		if strings.Contains(m.Content, "original-data") {
			t.Fatal("raw tool output not evicted")
		}
	}
	events, err := s.Events(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DeriveMessages(events, DeriveOptions{}); err != nil {
		t.Fatalf("checkpoint broke legacy message projection: %v", err)
	}
	got, ok, err := DeriveTaskCheckpoint(events)
	if err != nil || !ok || !reflect.DeepEqual(got, checkpoint) {
		t.Fatalf("checkpoint projection = %+v, %v, %v", got, ok, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	resumed, err := Resume(path)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	resumedEvents, err := resumed.Events(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got, ok, err = DeriveTaskCheckpoint(resumedEvents)
	if err != nil || !ok || got.RunID != checkpoint.RunID || len(got.Assumptions) != 1 {
		t.Fatalf("resumed checkpoint = %+v, %v, %v", got, ok, err)
	}
}

func TestTaskCheckpointSourcesAndBoundaries(t *testing.T) {
	s, store := fixtureSession(t)
	requireOK(t, s.AppendMeasuredTurn(1, true, nil, "run-a"))
	requireOK(t, s.AppendUserMessage("source"))
	requireOK(t, s.CheckpointTurn(1, ReasonModelStopped))
	var legacy struct {
		Turn   int    `json:"turn"`
		Reason string `json:"reason"`
	}
	requireOK(t, json.Unmarshal(store.events[3].Data, &legacy))
	if legacy.Turn != 1 || legacy.Reason != ReasonModelStopped {
		t.Fatal(legacy)
	}
	if s.CheckpointTurn(1, ReasonContinue) == nil {
		t.Fatal("duplicate end")
	}
	_, err := s.AppendSessionEnd(ReasonModelStopped)
	requireOK(t, err)
	if s.CheckpointTurn(1, ReasonContinue) == nil {
		t.Fatal("closed run")
	}
	requireOK(t, s.AppendMeasuredTurn(2, true, nil, "run-b"))
	if _, ok, err := DeriveTaskCheckpoint(store.events); err != nil || ok {
		t.Fatal("stale checkpoint", err)
	}
	if s.CheckpointTurn(1, ReasonContinue) == nil {
		t.Fatal("wrong turn")
	}
	requireOK(t, s.AppendUserMessage("new source"))                                                                                               // 7
	requireOK(t, s.AppendAssistantMessage(schema.Message{Content: "claim", ToolCalls: []schema.ToolCall{{ID: "a", Name: "write"}}}, PhaseAction)) // 8
	if s.CheckpointTurn(2, ReasonContinue) == nil {
		t.Fatal("pending request")
	}
	requireOK(t, s.AppendToolResult(schema.ToolResult{ToolCallID: "a", IsError: true, ErrorKind: errkind.Timeout, Output: "artifact:run-b/out.txt"}, "write", 1)) // 9
	requireOK(t, s.append(TypeContextCompacted, ContextCompacted{Summary: "guess"}))                                                                              // 10
	for name, e := range map[string]CheckpointEvidence{
		"other run": {EventSeq: 3}, "assistant": {EventSeq: 8}, "failed": {EventSeq: 9}, "summary": {EventSeq: 10}, "future": {EventSeq: 12}, "self": {EventSeq: 11}, "negative": {EventSeq: -1}, "other artifact": {ArtifactRef: "artifact:run-a/out.txt"}, "unconfirmed": {ArtifactRef: "artifact:run-b/out.txt"}, "path": {ArtifactRef: "artifact:run-b/../secret"}, "mixed": {EventSeq: 7, ArtifactRef: "artifact:run-b/out.txt"},
	} {
		t.Run(name, func(t *testing.T) {
			c := TaskCheckpoint{Version: 1, RunID: "run-b", Facts: []CheckpointFact{{Text: "claim", Evidence: []CheckpointEvidence{e}}}}
			if s.AppendTurnCheckpoint(2, ReasonContinue, c) == nil || len(store.events) != 10 {
				t.Fatal("invalid source accepted")
			}
			ev := events(cloneEvents(store.events))
			ev.add(TypeTurnEnd, TurnEnd{Turn: 2, Reason: ReasonContinue, Checkpoint: &c})
			if _, _, err := DeriveTaskCheckpoint(ev); err == nil {
				t.Fatal("invalid replay accepted")
			}
		})
	}
	if s.AppendTurnCheckpoint(2, ReasonContinue, TaskCheckpoint{Version: 99, RunID: "run-b"}) == nil {
		t.Fatal("unknown version")
	}
	requireOK(t, s.AppendTurnCheckpoint(2, ReasonContinue, TaskCheckpoint{Version: 1, RunID: "run-b", Facts: []CheckpointFact{{Text: "user input", Evidence: []CheckpointEvidence{{EventSeq: 7}}}}}))
	_, err = s.AppendRunEnd(ReasonError, &RunOutcome{ID: "run-b"})
	requireOK(t, err)
	got, ok, err := DeriveTaskCheckpoint(store.events)
	if err != nil || !ok || got.RunID != "run-b" {
		t.Fatal("current run checkpoint lost at run end", got, err)
	}
	if err := s.CheckpointTurn(2, ReasonContinue); err == nil {
		t.Fatal("ended run accepted another checkpoint")
	}
	_, err = s.AppendRunEnd(ReasonBudget, &RunOutcome{ID: "run-c"})
	requireOK(t, err)
	zero, err := DeriveTaskState(store.events)
	if err != nil || zero.RunID != "run-c" || !zero.Ended || zero.Checkpoint != nil || len(zero.Operations) != 0 {
		t.Fatal("zero-turn run inherited checkpoint", zero, err)
	}
}

func TestTaskCheckpointOnlyRestoresEvictedActiveRun(t *testing.T) {
	var log events
	log.add(TypeSessionStart, SessionStart{ID: "s"})
	log.add(TypeTurnStart, TurnStart{RunStart: true, RunID: "old", Turn: 1})
	log.add(TypeUserMessage, UserMessage{Content: "old input"})
	log.add(TypeTurnEnd, TurnEnd{Turn: 1, Reason: ReasonModelStopped, Checkpoint: &TaskCheckpoint{Version: 1, RunID: "old", Goal: "old marker"}})
	log.add(TypeSessionEnd, SessionEnd{Reason: ReasonModelStopped})
	log.add(TypeTurnStart, TurnStart{RunStart: true, RunID: "new", Turn: 2})
	log.add(TypeUserMessage, UserMessage{Content: "new input"})
	log.add(TypeAssistantMessage, AssistantMessage{Content: "observation"})
	log.add(TypeTurnEnd, TurnEnd{Turn: 2, Reason: ReasonContinue, Checkpoint: &TaskCheckpoint{Version: 1, RunID: "new", Goal: "new marker"}})
	log.add(TypeTurnStart, TurnStart{Turn: 3})
	check := func(max int, restore, want bool) {
		t.Helper()
		msgs, err := DeriveMessages(log, DeriveOptions{MaxMessages: max, RestoreTask: restore})
		requireOK(t, err)
		n := 0
		for _, m := range msgs {
			if strings.Contains(m.Content, "old marker") {
				t.Fatal("restored another run")
			}
			if strings.Contains(m.Content, "new marker") {
				if m.Role != schema.RoleUser || m.ToolCallID != "" {
					t.Fatal("checkpoint must be user-level context")
				}
				n++
			}
		}
		if (n == 1) != want || n > 1 {
			t.Fatalf("got %d checkpoint messages, want restore=%v", n, want)
		}
	}
	check(2, true, false) // only the previous run fell out of the window
	check(1, false, false)
	check(1, true, true)
	log.add(TypeContextCompacted, ContextCompacted{Dropped: []int64{8}})
	check(0, true, true)
	log.add(TypeTurnEnd, TurnEnd{Turn: 3, Reason: ReasonModelStopped})
	log.add(TypeSessionEnd, SessionEnd{Reason: ReasonModelStopped})
	check(0, true, false)
}

func TestTaskCheckpointAmbiguousAppendIsNotRetried(t *testing.T) {
	s, store := fixtureSession(t)
	if err := s.AppendMeasuredTurn(1, true, nil, "run-safe-id"); err != nil {
		t.Fatal(err)
	}
	store.appendErr = errors.New("ambiguous commit")
	store.commitOnError = true
	checkpoint := TaskCheckpoint{Version: TaskCheckpointVersion, RunID: "run-safe-id", Goal: "inspect only"}
	if err := s.AppendTurnCheckpoint(1, ReasonModelStopped, checkpoint); err == nil {
		t.Fatal("ambiguous append was acknowledged")
	}
	calls := store.appends
	if err := s.AppendTurnCheckpoint(1, ReasonModelStopped, checkpoint); err == nil || store.appends != calls {
		t.Fatal("ambiguous checkpoint append was retried")
	}
	fresh := &fixtureStore{events: cloneEvents(store.events)}
	resumed, err := OpenWithStore(context.Background(), fresh)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	events, err := resumed.Events(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got, ok, err := DeriveTaskCheckpoint(events)
	if err != nil || !ok || got.Goal != checkpoint.Goal {
		t.Fatalf("reopen did not resolve committed prefix: %+v %v %v", got, ok, err)
	}
}

func TestTaskCheckpointLegacyLogHasNoInferredState(t *testing.T) {
	events := []Event{{Seq: 1, Type: TypeSessionStart}}
	checkpoint, ok, err := DeriveTaskCheckpoint(events)
	if err != nil || ok || checkpoint.Goal != "" {
		t.Fatalf("legacy log inferred checkpoint: %+v %v %v", checkpoint, ok, err)
	}
}

func TestTaskStateRequiresReviewForLegacyInterruptedRunAndUnknownOperation(t *testing.T) {
	var log events
	log.add(TypeSessionStart, SessionStart{ID: "legacy"})
	log.add(TypeTurnStart, TurnStart{Turn: 1})
	log.add(TypeUserMessage, UserMessage{Content: "do something"})
	log.add(TypeAssistantMessage, AssistantMessage{ToolCalls: []Call{call("write", "write_file")}})
	state, err := DeriveTaskState(log)
	if err != nil || !state.Started || state.RunID != "" || !state.NeedsReview() {
		t.Fatalf("legacy interrupted run was not held for review: %+v %v", state, err)
	}
	log.add(TypeSessionEnd, SessionEnd{Reason: ReasonError})
	state, err = DeriveTaskState(log)
	if err != nil || !state.Ended || !state.NeedsReview() || len(state.Operations) != 1 || state.Operations[0].Status != "unknown" {
		t.Fatalf("terminal event erased operation state: %+v %v", state, err)
	}
}
