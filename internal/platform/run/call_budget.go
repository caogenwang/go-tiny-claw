package run

import (
	"errors"
	"math"
	"sync"

	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

var (
	ErrCallBudget  = errors.New("model call budget exhausted or blocked")
	ErrCallBound   = errors.New("model call requires finite trusted bounds")
	ErrCallUsage   = errors.New("model usage violates reserved bounds")
	ErrCallSettled = errors.New("model call reservation already settled")
)

// CallBudget is a conservative per-run allowance shared by main and summary
// providers. It is NOT recorded usage or a second bill. A trusted adapter must
// actually enforce the output cap and supply a model-specific input upper bound.
// Character estimates or truncating an already received response are not bounds.
// Keep the budget for the whole run; creating one per call defeats the allowance.
type CallBudget struct {
	mu              sync.Mutex
	limit, maxCalls int
	charged, calls  int
	blocked         bool
}

const maxBudgetCalls = 10000

func NewCallBudget(tokens, maxCalls int) (*CallBudget, error) {
	if tokens < 1 || maxCalls < 1 || maxCalls > maxBudgetCalls {
		return nil, ErrCallBound
	}
	return &CallBudget{limit: tokens, maxCalls: maxCalls}, nil
}

// CallBudgetState is internal conservative accounting, never Run.recorded_usage.
// ChargedTokens includes in-flight and unknown consumption at the reserved bound.
type CallBudgetState struct {
	ChargedTokens int
	Calls         int
	Blocked       bool
}

func (b *CallBudget) State() CallBudgetState {
	b.mu.Lock()
	defer b.mu.Unlock()
	return CallBudgetState{b.charged, b.calls, b.blocked}
}

type CallReservation struct {
	budget              *CallBudget
	input, output, cost int
	settled             bool // Protected by budget.mu, including concurrent duplicate settle.
}

// Reserve must be called before a single bounded attempt. Retries require a new
// reservation and slot; an SDK must not silently retry under the same allowance.
// Both bounds must already be justified by the trusted adapter/configuration.
func (b *CallBudget) Reserve(inputUpperBound, outputLimit int) (*CallReservation, error) {
	if b == nil || inputUpperBound < 1 || outputLimit < 1 || outputLimit > math.MaxInt-inputUpperBound {
		return nil, ErrCallBound
	}
	cost := inputUpperBound + outputLimit
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit < 1 || b.maxCalls < 1 {
		return nil, ErrCallBound
	}
	if b.blocked || b.calls >= b.maxCalls || cost > b.limit-b.charged {
		return nil, ErrCallBudget
	}
	b.charged += cost
	b.calls++
	return &CallReservation{budget: b, input: inputUpperBound, output: outputLimit, cost: cost}, nil
}

// Settle may refund only COMPLETE usage from a successful bounded attempt.
// nil usage and failed/canceled calls retain the whole reserve, even when a
// failure carries partial usage. Callers must preserve callErr separately.
// A bad usage report retains the reserve and latches the shared budget closed.
func (r *CallReservation) Settle(usage *schema.Usage, callErr error) error {
	if r == nil || r.budget == nil {
		return ErrCallBound
	}
	b := r.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	if r.settled {
		return ErrCallSettled
	}
	r.settled = true
	if usage != nil && (usage.PromptTokens < 0 || usage.CompletionTokens < 0 || usage.PromptTokens > r.input || usage.CompletionTokens > r.output) {
		b.blocked = true
		return ErrCallUsage
	}
	if callErr != nil || usage == nil {
		return nil
	}
	// The individual checks above imply this addition fits within checked cost.
	actual := usage.PromptTokens + usage.CompletionTokens
	b.charged -= r.cost - actual
	return nil
}
