package run

import (
	"errors"

	"github.com/caogenwang/go-tiny-claw/internal/session"
)

var ErrExecutionStillRunning = errors.New("executor has not confirmed stopping")

// CompletionEvidence is supplied only by the trusted executor after Run returns
// and resources are closed. It is not a user request and contains no error text.
// ExecutorStopped differs from CloseConfirmed: a close error is not success, but
// stopped execution can still be frozen as interrupted for persistence review.
type CompletionEvidence struct {
	ExecutorStopped bool
	CloseConfirmed  bool
	ExecutionFailed bool
	MaxTurnsReached bool // Trusted ErrMaxTurnsExceeded; not inferred from any failure.
	UserCanceled    bool
	BudgetReason    string
}

// Completion uses only the ending pair from THIS run's confirmed interval.
// Earlier session/end records can never explain a later run with no ending pair.
func Completion(status string, before, head int64, tail []session.Event, e CompletionEvidence) (string, string, error) {
	if !e.ExecutorStopped {
		return "", "", ErrExecutionStillRunning
	}
	if status != Running && status != CancelRequested {
		return "", "", errors.New("run is not active")
	}
	if !e.CloseConfirmed {
		return Interrupted, "persistence_unconfirmed", nil
	}
	if before < 1 || head < before {
		return "", "", errors.New("invalid confirmed interval")
	}
	if e.BudgetReason != "" && e.BudgetReason != "token_budget" && e.BudgetReason != "duration_budget" && e.BudgetReason != "budget" {
		return "", "", errors.New("invalid budget reason")
	}
	paired := false
	var turn session.TurnEnd
	var end session.SessionEnd
	if len(tail) == 2 && tail[0].Seq > before && tail[0].Seq == head-1 && tail[1].Seq == head && tail[0].Type == session.TypeTurnEnd && tail[1].Type == session.TypeSessionEnd {
		if tail[0].Decode(&turn) == nil && tail[1].Decode(&end) == nil && turn.Turn > 0 {
			paired = turn.Reason == end.Reason
			// The kernel checks limits between completed turns, before starting
			// the next turn. It then appends only session/end. This is NOT a
			// general relaxation of reason matching: only these two boundaries
			// plus independent trusted failure evidence can explain completion.
			if turn.Reason == session.ReasonContinue && e.ExecutionFailed {
				paired = (end.Reason == session.ReasonMaxTurns && e.MaxTurnsReached && e.BudgetReason == "") ||
					(end.Reason == session.ReasonBudget && e.BudgetReason != "")
			}
		}
	}
	if paired && (end.Reason == session.ReasonError || end.Reason == session.ReasonBudget || end.Reason == session.ReasonModelStopped || end.Reason == session.ReasonMaxTurns) {
		// Bounded providers normally cause kernel ReasonError, not ReasonBudget.
		// Only trusted stopped/closed executor evidence may explain that failure
		// as a platform budget stop; it never rewrites the stored kernel events.
		if e.BudgetReason != "" {
			if e.ExecutionFailed || end.Reason == session.ReasonBudget {
				return Failed, e.BudgetReason, nil
			}
			return "", "", errors.New("budget evidence without execution failure")
		}
		switch end.Reason {
		case session.ReasonModelStopped:
			if !e.ExecutionFailed {
				return Succeeded, "model_stopped", nil
			}
			return Failed, "execution_error", nil
		case session.ReasonMaxTurns:
			return Failed, "max_turns", nil
		case session.ReasonBudget:
			return Failed, "budget", nil
		case session.ReasonError:
			if status == CancelRequested && e.UserCanceled {
				return Canceled, "user_canceled", nil
			}
			return Failed, "execution_error", nil
		}
	}
	if status == CancelRequested && e.UserCanceled && e.BudgetReason == "" {
		return Canceled, "user_canceled", nil
	}
	return Interrupted, "persistence_unconfirmed", nil
}
