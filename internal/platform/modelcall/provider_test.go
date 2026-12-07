package modelcall

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/harness"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	"github.com/caogenwang/go-tiny-claw/internal/provider"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// These synthetic protocol bounds test control flow, not any real tokenizer,
// vendor output cap, HTTP stream, model consumption or PostgreSQL lifecycle.
type backendFixture struct {
	bound                func(context.Context, []schema.Message, []schema.ToolDefinition) (int, error)
	attempt              func(context.Context, []schema.Message, []schema.ToolDefinition, int) (Reply, error)
	preflights, attempts atomic.Int32
}

func (b *backendFixture) InputUpperBound(ctx context.Context, msgs []schema.Message, tools []schema.ToolDefinition) (int, error) {
	b.preflights.Add(1)
	if b.bound != nil {
		return b.bound(ctx, msgs, tools)
	}
	return 5, nil
}

func (b *backendFixture) GenerateBounded(ctx context.Context, msgs []schema.Message, tools []schema.ToolDefinition, output int) (Reply, error) {
	b.attempts.Add(1)
	if b.attempt != nil {
		return b.attempt(ctx, msgs, tools, output)
	}
	return Reply{Message: &schema.Message{Role: schema.RoleAssistant, Content: "fixture reply"}, ResourcesClosed: true}, nil
}

func fixtureSpec(b Backend) Spec { return Spec{Backend: b, OutputLimit: 5, Timeout: 10 * time.Second} }

func newGroupFixture(t *testing.T, tokens, calls int, main Spec, summary *Spec) *Group {
	t.Helper()
	budget, err := run.NewCallBudget(tokens, calls)
	if err != nil {
		t.Fatal(err)
	}
	slots, err := scheduler.NewCallSlots(scheduler.CallSlotLimits{Global: 1, PerTenant: 1, MaxWaiters: 1, PerTenantWaiters: 1, WaitTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	g, err := New(context.Background(), budget, slots, "tenant_a", main, summary)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close(); slots.Close() })
	return g
}

func receiveSignal(t *testing.T, c <-chan struct{}) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(3 * time.Second):
		t.Fatal("fixture did not reach expected state")
	}
}

func TestMainSummaryShareBudgetAndFatalContext(t *testing.T) {
	mainUsage := &schema.Usage{PromptTokens: 2, CompletionTokens: 1}
	main := &backendFixture{attempt: func(_ context.Context, _ []schema.Message, _ []schema.ToolDefinition, output int) (Reply, error) {
		if output != 5 {
			return Reply{ResourcesClosed: true}, ErrConfig
		}
		return Reply{Message: &schema.Message{Role: schema.RoleAssistant, Usage: mainUsage}, UsageComplete: true, ResourcesClosed: true}, nil
	}}
	summary := &backendFixture{attempt: func(context.Context, []schema.Message, []schema.ToolDefinition, int) (Reply, error) {
		return Reply{Message: &schema.Message{Role: schema.RoleAssistant, Usage: &schema.Usage{PromptTokens: 4, CompletionTokens: 1}}, ResourcesClosed: true}, nil
	}}
	spec := fixtureSpec(summary)
	g := newGroupFixture(t, 20, 5, fixtureSpec(main), &spec)
	if _, ok := g.Main().(provider.StreamingProvider); ok {
		t.Fatal("unchecked streaming path exposed")
	}
	msg, err := g.Main().Generate(context.Background(), nil, nil)
	if err != nil || msg == nil || msg.Usage == nil {
		t.Fatal(msg, err)
	}
	msg.Usage.PromptTokens = 0
	if mainUsage.PromptTokens != 2 {
		t.Fatal("usage ownership aliased")
	}
	msg, err = g.Summary().Generate(context.Background(), nil, nil)
	if err != nil || msg == nil || msg.Usage != nil {
		t.Fatal("partial usage advertised as complete", msg, err)
	}
	if got := g.budget.State(); got.ChargedTokens != 13 || got.Calls != 2 {
		t.Fatal(got)
	}
	if _, err := g.Summary().Generate(context.Background(), nil, nil); !errors.Is(err, run.ErrCallBudget) {
		t.Fatal(err)
	}
	if !errors.Is(context.Cause(g.Context()), run.ErrCallBudget) || !errors.Is(g.Err(), run.ErrCallBudget) {
		t.Fatal("fatal summary did not stop run", g.Err())
	}
	if _, err := g.Main().Generate(context.Background(), nil, nil); !errors.Is(err, run.ErrCallBudget) {
		t.Fatal("main bypassed summary stop", err)
	}
	if main.attempts.Load() != 1 || summary.attempts.Load() != 1 {
		t.Fatal("budget rejection reached backend")
	}
	if err := g.Close(); err != nil {
		t.Fatal("budget exhaustion is not closure failure", err)
	}
	if got := g.slots.State(); got != (scheduler.CallSlotState{}) {
		t.Fatal("slots leaked", got)
	}
}

func TestUntrustedBoundNeverStartsAttempt(t *testing.T) {
	for _, bound := range []int{-1, 0} {
		t.Run("invalid", func(t *testing.T) {
			b := &backendFixture{bound: func(context.Context, []schema.Message, []schema.ToolDefinition) (int, error) { return bound, nil }}
			g := newGroupFixture(t, 100, 5, fixtureSpec(b), nil)
			if _, err := g.Main().Generate(context.Background(), nil, nil); !errors.Is(err, run.ErrCallBound) {
				t.Fatal(err)
			}
			if b.attempts.Load() != 0 || g.budget.State().Calls != 0 || g.slots.State().Active != 0 {
				t.Fatal("unbounded call admitted")
			}
		})
	}
	b := &backendFixture{bound: func(context.Context, []schema.Message, []schema.ToolDefinition) (int, error) {
		return 5, errors.New("bound unavailable")
	}}
	g := newGroupFixture(t, 100, 5, fixtureSpec(b), nil)
	if _, err := g.Main().Generate(context.Background(), nil, nil); !errors.Is(err, run.ErrCallBound) {
		t.Fatal(err)
	}
	if b.attempts.Load() != 0 {
		t.Fatal("failed bound ignored")
	}
}

func TestFailedAttemptAndRetryReserveIndependently(t *testing.T) {
	upstreamErr := errors.New("fixture upstream failure")
	var calls atomic.Int32
	b := &backendFixture{attempt: func(context.Context, []schema.Message, []schema.ToolDefinition, int) (Reply, error) {
		msg := &schema.Message{Role: schema.RoleAssistant, Usage: &schema.Usage{}}
		if calls.Add(1) == 1 {
			return Reply{Message: msg, UsageComplete: true, ResourcesClosed: true}, upstreamErr
		}
		return Reply{Message: msg, UsageComplete: true, ResourcesClosed: true}, nil
	}}
	g := newGroupFixture(t, 30, 2, fixtureSpec(b), nil)
	if _, err := g.Main().Generate(context.Background(), nil, nil); !errors.Is(err, upstreamErr) {
		t.Fatal("call error lost", err)
	}
	if g.Err() != nil || g.budget.State().ChargedTokens != 10 {
		t.Fatal("ordinary summary failure should retain reserve, not hard-stop", g.Err())
	}
	msg, err := g.Main().Generate(context.Background(), nil, nil)
	if err != nil || msg == nil || msg.Usage == nil {
		t.Fatal(msg, err)
	}
	if got := g.budget.State(); got.ChargedTokens != 10 || got.Calls != 2 {
		t.Fatal("retry reused reservation", got)
	}
	if _, err := g.Main().Generate(context.Background(), nil, nil); !errors.Is(err, run.ErrCallBudget) {
		t.Fatal("zero usage bypassed call count", err)
	}
	if b.attempts.Load() != 2 || g.slots.State().Active != 0 {
		t.Fatal("hidden attempt or lease leak")
	}
}

func TestInvalidUsageAndMissingReplyStopRun(t *testing.T) {
	for _, usage := range []*schema.Usage{{PromptTokens: -1}, {CompletionTokens: -1}, {PromptTokens: 6}, {CompletionTokens: 6}} {
		b := &backendFixture{attempt: func(context.Context, []schema.Message, []schema.ToolDefinition, int) (Reply, error) {
			return Reply{Message: &schema.Message{Role: schema.RoleAssistant, Usage: usage}, UsageComplete: true, ResourcesClosed: true}, nil
		}}
		g := newGroupFixture(t, 100, 5, fixtureSpec(b), nil)
		if _, err := g.Main().Generate(context.Background(), nil, nil); !errors.Is(err, run.ErrCallUsage) {
			t.Fatal(usage, err)
		}
		if got := g.budget.State(); !got.Blocked || got.ChargedTokens != 10 {
			t.Fatal(got)
		}
		if g.Context().Err() == nil || g.slots.State().Active != 0 {
			t.Fatal("invalid usage ignored")
		}
	}
	b := &backendFixture{attempt: func(context.Context, []schema.Message, []schema.ToolDefinition, int) (Reply, error) {
		return Reply{ResourcesClosed: true}, nil
	}}
	g := newGroupFixture(t, 100, 5, fixtureSpec(b), nil)
	if _, err := g.Main().Generate(context.Background(), nil, nil); !errors.Is(err, ErrReply) {
		t.Fatal("nil reply escaped into engine", err)
	}
	if g.budget.State().ChargedTokens != 10 {
		t.Fatal("invalid result refunded")
	}
}

func TestAttemptDeadlineRejectsLateSuccessAndRetainsReserve(t *testing.T) {
	b := &backendFixture{attempt: func(ctx context.Context, _ []schema.Message, _ []schema.ToolDefinition, _ int) (Reply, error) {
		<-ctx.Done()
		return Reply{Message: &schema.Message{Role: schema.RoleAssistant, Usage: &schema.Usage{}}, UsageComplete: true, ResourcesClosed: true}, nil
	}}
	spec := fixtureSpec(b)
	spec.Timeout = 100 * time.Millisecond
	g := newGroupFixture(t, 100, 5, spec, nil)
	if _, err := g.Main().Generate(context.Background(), nil, nil); !errors.Is(err, ErrCallTimeout) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if g.budget.State().ChargedTokens != 10 || g.slots.State().Active != 0 {
		t.Fatal("late successful zero refunded or leaked")
	}
	if g.Context().Err() == nil {
		t.Fatal("deadline did not stop run")
	}
}

func TestPreflightHasDeadlineAndOwnsSlot(t *testing.T) {
	var g *Group
	b := &backendFixture{bound: func(ctx context.Context, _ []schema.Message, _ []schema.ToolDefinition) (int, error) {
		if g.slots.State().Active != 1 {
			return 0, ErrConfig
		}
		<-ctx.Done()
		return 5, nil
	}}
	spec := fixtureSpec(b)
	spec.Timeout = 100 * time.Millisecond
	g = newGroupFixture(t, 100, 5, spec, nil)
	if _, err := g.Main().Generate(context.Background(), nil, nil); !errors.Is(err, ErrCallTimeout) {
		t.Fatal(err)
	}
	if b.attempts.Load() != 0 || g.budget.State().Calls != 0 || g.slots.State().Active != 0 {
		t.Fatal("preflight deadline bypassed")
	}
}

func TestCloseWaitsForActualReturnAndKeepsLease(t *testing.T) {
	started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	b := &backendFixture{attempt: func(ctx context.Context, _ []schema.Message, _ []schema.ToolDefinition, _ int) (Reply, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		<-release // Simulate cleanup that has not yet confirmed completion.
		return Reply{ResourcesClosed: true}, ctx.Err()
	}}
	g := newGroupFixture(t, 100, 5, fixtureSpec(b), nil)
	var wg sync.WaitGroup
	var releaseOnce sync.Once
	finishCleanup := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() { finishCleanup(); g.Close(); wg.Wait() })
	resultC, closeC := make(chan error, 1), make(chan error, 1)
	wg.Add(1)
	go func() { defer wg.Done(); _, err := g.Main().Generate(context.Background(), nil, nil); resultC <- err }()
	receiveSignal(t, started)
	wg.Add(1)
	go func() { defer wg.Done(); closeC <- g.Close() }()
	receiveSignal(t, canceled)
	select {
	case err := <-closeC:
		t.Fatal("Close returned before actual backend return", err)
	default:
	}
	if got := g.slots.State(); got.Active != 1 {
		t.Fatal("cancel released live lease", got)
	}
	finishCleanup()
	if err := <-resultC; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := <-closeC; err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if got := g.slots.State(); got != (scheduler.CallSlotState{}) {
		t.Fatal("closed resources still leased", got)
	}
	if _, err := g.Main().Generate(context.Background(), nil, nil); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
}

func TestUnknownClosureRetainsLeaseAndStopsGlobalAdmission(t *testing.T) {
	// The uncertainty is a fixture flag, not a leaked real stream or goroutine.
	b := &backendFixture{attempt: func(context.Context, []schema.Message, []schema.ToolDefinition, int) (Reply, error) {
		return Reply{Message: &schema.Message{Role: schema.RoleAssistant, Usage: &schema.Usage{}}, UsageComplete: true}, nil
	}}
	g := newGroupFixture(t, 100, 5, fixtureSpec(b), nil)
	if _, err := g.Main().Generate(context.Background(), nil, nil); !errors.Is(err, ErrResourcesUnconfirmed) {
		t.Fatal(err)
	}
	if g.budget.State().ChargedTokens != 10 || g.slots.State().Active != 1 {
		t.Fatal("uncertain call refunded or released")
	}
	if _, err := g.slots.Acquire(context.Background(), "tenant_b"); !errors.Is(err, scheduler.ErrCallSlotsClosed) {
		t.Fatal("global admission remained open", err)
	}
	if err := g.Close(); !errors.Is(err, ErrResourcesUnconfirmed) {
		t.Fatal("uncertainty reported as successful close", err)
	}
	if g.slots.State().Active != 1 {
		t.Fatal("Close reclaimed uncertain stream")
	}
}

func TestControllerConfigurationAndCallerCancellation(t *testing.T) {
	g := newGroupFixture(t, 100, 5, fixtureSpec(&backendFixture{}), nil)
	for _, spec := range []Spec{{}, {Backend: &backendFixture{}, OutputLimit: 0, Timeout: time.Second}, {Backend: &backendFixture{}, OutputLimit: 5, Timeout: 2 * time.Minute}} {
		if _, err := New(context.Background(), g.budget, g.slots, "tenant_a", spec, nil); !errors.Is(err, ErrConfig) {
			t.Fatal(spec, err)
		}
	}
	if _, err := New(context.Background(), g.budget, g.slots, "../tenant", fixtureSpec(&backendFixture{}), nil); !errors.Is(err, ErrConfig) {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := g.Main().Generate(ctx, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if got := g.budget.State(); got.Calls != 0 || got.ChargedTokens != 0 {
		t.Fatal("canceled caller attempted model", got)
	}
	if g.Summary() != nil {
		t.Fatal("missing summary should use kernel main fallback")
	}
}

func TestControllerRunsThroughRealHarnessWithSyntheticBackend(t *testing.T) {
	b := &backendFixture{attempt: func(_ context.Context, msgs []schema.Message, _ []schema.ToolDefinition, output int) (Reply, error) {
		if len(msgs) == 0 || output != 5 {
			return Reply{ResourcesClosed: true}, ErrConfig
		}
		return Reply{Message: &schema.Message{Role: schema.RoleAssistant, Content: "fixture finished", Usage: &schema.Usage{PromptTokens: 2, CompletionTokens: 1}}, UsageComplete: true, ResourcesClosed: true}, nil
	}}
	g := newGroupFixture(t, 100, 5, fixtureSpec(b), nil)
	result, runErr := harness.Run(g.Context(), business.Business{Name: "modelcall_fixture"}, harness.Options{
		WorkDir: t.TempDir(), SessionID: "fixture_session", Model: "synthetic_protocol", Prompt: "fixture task",
		Provider: g.Main(), SummaryProvider: g.Summary(), MaxTurns: 2, MaxTokens: 100, MaxDuration: 10 * time.Second,
	})
	if result != nil && result.Session != nil {
		t.Cleanup(func() { result.Session.Close() })
	}
	if runErr != nil || result == nil || result.Session == nil {
		t.Fatal(result, runErr)
	}
	events, err := result.Session.Events(context.Background())
	if err != nil || len(events) < 2 {
		t.Fatal(err)
	}
	var end session.SessionEnd
	last := events[len(events)-1]
	if last.Type != session.TypeSessionEnd || last.Decode(&end) != nil || end.Reason != session.ReasonModelStopped {
		t.Fatal("harness did not confirm ending", last.Type, end)
	}
	if b.attempts.Load() != 1 || g.budget.State().ChargedTokens != 3 {
		t.Fatal("adapter not used by harness")
	}
	if err := result.Session.Close(); err != nil {
		t.Fatal(err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	if g.slots.State().Active != 0 {
		t.Fatal("harness call slot leaked")
	}
}

func TestBackendHardErrorsCannotBeSummaryFallback(t *testing.T) {
	for _, hardErr := range []error{ErrOutputLimit, context.DeadlineExceeded, ErrModelProtocol, ErrModelResponseSize, run.ErrCallBound, run.ErrCallBudget, run.ErrCallUsage} {
		t.Run(hardErr.Error(), func(t *testing.T) {
			main := &backendFixture{}
			backend := &backendFixture{attempt: func(context.Context, []schema.Message, []schema.ToolDefinition, int) (Reply, error) {
				return Reply{ResourcesClosed: true, Message: &schema.Message{Role: schema.RoleAssistant, Usage: &schema.Usage{}}, UsageComplete: true}, hardErr
			}}
			summary := fixtureSpec(backend)
			g := newGroupFixture(t, 100, 5, fixtureSpec(main), &summary)
			if _, err := g.Summary().Generate(g.Context(), nil, nil); !errors.Is(err, hardErr) || !errors.Is(g.Err(), hardErr) || !errors.Is(context.Cause(g.Context()), hardErr) {
				t.Fatal("backend hard failure swallowed", err, g.Err())
			}
			if _, err := g.Main().Generate(g.Context(), nil, nil); err == nil || main.attempts.Load() != 0 {
				t.Fatal("main bypassed failed summary", err)
			}
			if g.budget.State().ChargedTokens != 10 || g.budget.State().Calls != 1 || g.slots.State().Active != 0 {
				t.Fatal("hard failure refunded or leaked")
			}
		})
	}
}

func TestHarnessThinkingAndActionCannotResetCallBudget(t *testing.T) {
	b := &backendFixture{attempt: func(context.Context, []schema.Message, []schema.ToolDefinition, int) (Reply, error) {
		return Reply{Message: &schema.Message{Role: schema.RoleAssistant, Content: "fixture thought", Usage: &schema.Usage{}}, UsageComplete: true, ResourcesClosed: true}, nil
	}}
	g := newGroupFixture(t, 100, 1, fixtureSpec(b), nil)
	result, runErr := harness.Run(g.Context(), business.Business{Name: "modelcall_fixture"}, harness.Options{
		WorkDir: t.TempDir(), SessionID: "thinking_fixture", Model: "synthetic_protocol", Prompt: "fixture task", Thinking: true,
		Provider: g.Main(), MaxTurns: 2, MaxTokens: 100, MaxDuration: 10 * time.Second,
	})
	if result != nil && result.Session != nil {
		t.Cleanup(func() { result.Session.Close() })
	}
	if runErr == nil || result == nil || result.Session == nil {
		t.Fatal("harness accepted exhausted action", result, runErr)
	}
	if !errors.Is(g.Err(), run.ErrCallBudget) || b.attempts.Load() != 1 {
		t.Fatal("action bypassed thinking call cap", g.Err(), b.attempts.Load())
	}
	if got := g.budget.State(); got.Calls != 1 || got.ChargedTokens != 0 {
		t.Fatal("successful zero reset call count", got)
	}
	if err := result.Session.Close(); err != nil {
		t.Fatal(err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	if g.slots.State().Active != 0 {
		t.Fatal("budget failure leaked call slot")
	}
}
