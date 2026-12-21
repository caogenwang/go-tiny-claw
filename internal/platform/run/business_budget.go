package run

import (
	"errors"
	"time"
)

var ErrBusinessDeadline = errors.New("business root deadline reached")

type BusinessStage uint8

const (
	BusinessRoute BusinessStage = iota + 1
	BusinessReadOnly
)

// BusinessAllowance is a conservative execution limit, not recorded usage.
type BusinessAllowance struct {
	Tokens int
	Calls  int
}

// BusinessBudget is the finite allocation to persist at acceptance. Derivation
// carries this same allocation and deadline. The two stages have disjoint
// allowances: unused or unreported route usage never increases the child limit.
// This does not authorize a fresh execution of an already-started stage.
type BusinessBudget struct {
	Root, Route, ReadOnly BusinessAllowance
	Deadline              time.Time
}

// NewBusinessBudget anchors the absolute cutoff to trusted acceptance time,
// not to claim time. Queue wait therefore reduces the time available to run.
func NewBusinessBudget(acceptedAt time.Time, duration time.Duration, root, route, readOnly BusinessAllowance) (BusinessBudget, error) {
	if acceptedAt.IsZero() || duration <= 0 {
		return BusinessBudget{}, ErrCallBound
	}
	b := BusinessBudget{Root: root, Route: route, ReadOnly: readOnly, Deadline: acceptedAt.Add(duration)}
	if err := b.validate(); err != nil {
		return BusinessBudget{}, err
	}
	return b, nil
}

func (b BusinessBudget) validate() error {
	// Even the smallest bounded call needs positive input and output reserves.
	const minStageTokens = 2
	if b.Deadline.IsZero() || b.Root.Tokens < 1 || b.Root.Calls < 1 || b.Root.Calls > maxBudgetCalls ||
		b.Route.Tokens < minStageTokens || b.Route.Calls < 1 || b.ReadOnly.Tokens < minStageTokens || b.ReadOnly.Calls < 1 ||
		b.Route.Tokens > b.Root.Tokens || b.ReadOnly.Tokens > b.Root.Tokens-b.Route.Tokens ||
		b.Route.Calls > b.Root.Calls || b.ReadOnly.Calls > b.Root.Calls-b.Route.Calls {
		return ErrCallBound
	}
	return nil
}

// ForStage checks the full persisted allocation again and returns that stage's
// cap and the unchanged root cutoff. The caller checks at derivation and claim
// and applies the deadline as a context deadline throughout actual execution;
// this helper neither claims nor transitions a Run.
func (b BusinessBudget) ForStage(stage BusinessStage, now time.Time) (BusinessAllowance, time.Time, error) {
	if err := b.validate(); err != nil {
		return BusinessAllowance{}, time.Time{}, err
	}
	var allowance BusinessAllowance
	switch stage {
	case BusinessRoute:
		allowance = b.Route
	case BusinessReadOnly:
		allowance = b.ReadOnly
	default:
		return BusinessAllowance{}, time.Time{}, ErrCallBound
	}
	if now.IsZero() {
		return BusinessAllowance{}, time.Time{}, ErrCallBound
	}
	if !now.Before(b.Deadline) {
		return BusinessAllowance{}, time.Time{}, ErrBusinessDeadline
	}
	return allowance, b.Deadline, nil
}
