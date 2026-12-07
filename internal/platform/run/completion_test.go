package run

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/session"
)

func endingPair(reason string) []session.Event {
	turn, _ := json.Marshal(session.TurnEnd{Turn: 1, Reason: reason})
	end, _ := json.Marshal(session.SessionEnd{Reason: reason})
	return []session.Event{{Seq: 4, Type: session.TypeTurnEnd, Data: turn}, {Seq: 5, Type: session.TypeSessionEnd, Data: end}}
}

func TestCompletionPlatformBudgetEvidenceDoesNotRewriteKernelEnding(t *testing.T) {
	for _, reason := range []string{"token_budget", "duration_budget", "budget"} {
		for _, ending := range []string{session.ReasonError, session.ReasonBudget, session.ReasonModelStopped} {
			tail := endingPair(ending)
			e := CompletionEvidence{ExecutorStopped: true, CloseConfirmed: true, ExecutionFailed: true, BudgetReason: reason, UserCanceled: true}
			status, got, err := Completion(CancelRequested, 1, 5, tail, e)
			if err != nil || status != Failed || got != reason {
				t.Fatal(status, got, err)
			}
			var end session.SessionEnd
			if tail[1].Decode(&end) != nil || end.Reason != ending {
				t.Fatal("kernel ending changed")
			}
			status, got, err = Completion(Running, 5, 5, tail, e)
			if err != nil || status != Interrupted || got != "persistence_unconfirmed" {
				t.Fatal("prior run used as budget proof", status, got, err)
			}
			e.CloseConfirmed = false
			status, got, err = Completion(Running, 1, 5, tail, e)
			if err != nil || status != Interrupted || got != "persistence_unconfirmed" {
				t.Fatal("budget bypassed close evidence", status, got, err)
			}
		}
	}
	for _, e := range []CompletionEvidence{
		{ExecutorStopped: true, CloseConfirmed: true, BudgetReason: "token_budget"},
		{ExecutorStopped: true, CloseConfirmed: true, ExecutionFailed: true, BudgetReason: "untrusted"},
	} {
		if _, _, err := Completion(Running, 1, 5, endingPair(session.ReasonModelStopped), e); err == nil {
			t.Fatal("invalid budget evidence accepted")
		}
	}
}

func TestCompletionRequiresStopCloseAndThisRunEnding(t *testing.T) {
	base := CompletionEvidence{ExecutorStopped: true, CloseConfirmed: true}
	for _, tc := range []struct {
		name, current, ending, wantStatus, wantReason string
		before, head                                  int64
		evidence                                      CompletionEvidence
	}{
		{"normal", Running, session.ReasonModelStopped, Succeeded, "model_stopped", 1, 5, base},
		{"late cancel", CancelRequested, session.ReasonModelStopped, Succeeded, "model_stopped", 1, 5, base},
		{"max turns", Running, session.ReasonMaxTurns, Failed, "max_turns", 1, 5, base},
		{"budget", Running, session.ReasonBudget, Failed, "budget", 1, 5, base},
		{"execution error", Running, session.ReasonError, Failed, "execution_error", 1, 5, base},
		{"no ending", Running, "", Interrupted, "persistence_unconfirmed", 1, 5, base},
		{"previous run ending", Running, session.ReasonModelStopped, Interrupted, "persistence_unconfirmed", 5, 5, base},
		{"close failed", Running, session.ReasonModelStopped, Interrupted, "persistence_unconfirmed", 1, 5, CompletionEvidence{ExecutorStopped: true}},
		{"explicit cancel", CancelRequested, "", Canceled, "user_canceled", 5, 5, CompletionEvidence{ExecutorStopped: true, CloseConfirmed: true, UserCanceled: true}},
		{"unpersisted cancel", Running, "", Interrupted, "persistence_unconfirmed", 5, 5, CompletionEvidence{ExecutorStopped: true, CloseConfirmed: true, UserCanceled: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tail []session.Event
			if tc.ending != "" {
				tail = endingPair(tc.ending)
			}
			status, reason, err := Completion(tc.current, tc.before, tc.head, tail, tc.evidence)
			if err != nil || status != tc.wantStatus || reason != tc.wantReason {
				t.Fatal(status, reason, err)
			}
		})
	}
	if _, _, err := Completion(Running, 1, 5, endingPair(session.ReasonModelStopped), CompletionEvidence{}); !errors.Is(err, ErrExecutionStillRunning) {
		t.Fatal("active resources finalized", err)
	}
}

func boundaryEndingPair(reason string) []session.Event {
	tail := endingPair(reason)
	tail[0].Data, _ = json.Marshal(session.TurnEnd{Turn: 1, Reason: session.ReasonContinue})
	return tail
}

func TestCompletionKernelBoundaryRequiresIndependentFailureEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, ending, budget, want string
		maxTurns                   bool
	}{
		{"turn limit", session.ReasonMaxTurns, "", "max_turns", true},
		{"token limit", session.ReasonBudget, "token_budget", "token_budget", false},
		{"duration limit", session.ReasonBudget, "duration_budget", "duration_budget", false},
		{"unspecified limit", session.ReasonBudget, "budget", "budget", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := CompletionEvidence{ExecutorStopped: true, CloseConfirmed: true, ExecutionFailed: true, MaxTurnsReached: tc.maxTurns, BudgetReason: tc.budget}
			tail := boundaryEndingPair(tc.ending)
			original, _ := json.Marshal(tail)
			for _, current := range []string{Running, CancelRequested} {
				status, reason, err := Completion(current, 1, 5, tail, e)
				if err != nil || status != Failed || reason != tc.want {
					t.Fatal(status, reason, err)
				}
			}
			current, _ := json.Marshal(tail)
			if string(original) != string(current) {
				t.Fatal("boundary interpretation rewrote events")
			}
			for _, rejection := range []string{"not closed", "not failed", "no limit proof", "conflicting limit", "prior run", "prior turn", "missing turn", "missing end", "sequence gap", "wrong head", "zero turn", "wrong turn reason", "normal end", "error end", "malformed turn", "malformed end"} {
				t.Run(rejection, func(t *testing.T) {
					ev := e
					pair := boundaryEndingPair(tc.ending)
					before, head := int64(1), int64(5)
					switch rejection {
					case "not closed":
						ev.CloseConfirmed = false
					case "not failed":
						ev.ExecutionFailed = false
					case "no limit proof":
						ev.MaxTurnsReached, ev.BudgetReason = false, ""
					case "conflicting limit":
						if tc.maxTurns {
							ev.BudgetReason = "token_budget"
						} else {
							pair = boundaryEndingPair(session.ReasonMaxTurns)
							ev.MaxTurnsReached = true
						}
					case "prior run":
						before = head
					case "prior turn":
						before = pair[0].Seq
					case "missing turn":
						pair = pair[1:]
					case "missing end":
						pair = pair[:1]
					case "sequence gap":
						pair[0].Seq--
					case "wrong head":
						head++
					case "zero turn":
						pair[0].Data, _ = json.Marshal(session.TurnEnd{Reason: session.ReasonContinue})
					case "wrong turn reason":
						pair[0].Data, _ = json.Marshal(session.TurnEnd{Turn: 1, Reason: session.ReasonError})
					case "normal end":
						pair = boundaryEndingPair(session.ReasonModelStopped)
					case "error end":
						pair = boundaryEndingPair(session.ReasonError)
					case "malformed turn":
						pair[0].Data = json.RawMessage(`{`)
					case "malformed end":
						pair[1].Data = json.RawMessage(`{`)
					}
					status, reason, err := Completion(Running, before, head, pair, ev)
					if err != nil || status != Interrupted || reason != "persistence_unconfirmed" {
						t.Fatal("invalid boundary certified", status, reason, err)
					}
				})
			}
		})
	}
}
