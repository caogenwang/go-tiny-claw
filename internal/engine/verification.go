package engine

import (
	"context"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/caogenwang/go-tiny-claw/internal/session"
)

var ErrVerification = errors.New("产物验证未通过")

type verifier func(context.Context, string, session.TaskState, string) session.Verification

func WithVerification(check verifier, maxRepairs int) EngineOption {
	return func(e *AgentEngine) { e.verify, e.maxRepairs = check, maxRepairs }
}

// Verify outside the session lock. The checkpoint must still match this action
// when it commits; a storage conflict must not publish a pass or trigger repair.
func (e *AgentEngine) checkAnswer(ctx context.Context, s *session.Session, turn int, run *session.RunOutcome, answer string) (bool, error) {
	events, err := s.Events(context.WithoutCancel(ctx))
	if err != nil {
		return false, err
	}
	state, err := session.DeriveTaskState(events)
	if err != nil {
		return false, err
	}
	if len(events) == 0 || state.RunID != run.ID || state.Ended || events[len(events)-1].Type != session.TypeAssistantMessage {
		return false, session.ErrConflict
	}
	last := events[len(events)-1]
	var action session.AssistantMessage
	if last.Decode(&action) != nil || action.Phase != session.PhaseAction || len(action.ToolCalls) != 0 || utf8.ValidString(answer) && action.Content != answer {
		return false, session.ErrConflict
	}
	v := e.verify(ctx, s.WorkDir, state, answer)
	v.ActionSeq = events[len(events)-1].Seq
	reason := session.ReasonModelStopped
	var failure error
	if v.Status != session.Passed {
		reason = session.ReasonError
		failure = fmt.Errorf("%w (%s/%s)：%s", ErrVerification, v.Status, v.Code, v.Hint())
		if ctx.Err() != nil {
			failure = errors.Join(failure, ctx.Err(), context.Cause(ctx))
		}
		if budget, err := e.budgetSpent(ctx, s); err != nil {
			return false, errors.Join(failure, err)
		} else if budget != "" {
			reason = session.ReasonBudget
		} else if v.Repairable() && run.Checks < e.maxRepairs && ctx.Err() == nil {
			reason = session.ReasonContinue
			for _, op := range state.Operations {
				if op.EffectUnknown || op.Status == "unknown" {
					reason = session.ReasonError
					break
				}
			}
		}
	}
	if err := s.CheckpointVerification(turn, reason, v); err != nil {
		return false, errors.Join(failure, err)
	}
	run.Checks++
	run.Verification = v.Status
	if reason == session.ReasonContinue {
		return false, nil
	}
	return true, failure
}
