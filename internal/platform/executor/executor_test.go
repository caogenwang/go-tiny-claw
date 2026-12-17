package executor

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/engine"
	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/modelcall"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// Only a test Store/repository. Web production remains PostgreSQL-only.
type storeFixture struct {
	mu                         sync.Mutex
	events                     []session.Event
	closed                     bool
	closeErr                   error
	failType                   string
	commitOnError              bool
	closeStarted, closeRelease chan struct{}
	closeOnce                  sync.Once
}

func (s *storeFixture) Head(ctx context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if s.closed {
		return 0, session.ErrClosed
	}
	return int64(len(s.events)), nil
}
func (s *storeFixture) ReadAfter(ctx context.Context, after int64, limit int) ([]session.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.closed {
		return nil, session.ErrClosed
	}
	if after < 0 || after > int64(len(s.events)) || limit < 1 {
		return nil, session.ErrInvalidRange
	}
	end := len(s.events)
	if end-int(after) > limit {
		end = int(after) + limit
	}
	return append([]session.Event(nil), s.events[int(after):end]...), nil
}
func (s *storeFixture) Append(ctx context.Context, before int64, typ string, data any) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if s.closed {
		return 0, session.ErrClosed
	}
	if before != int64(len(s.events)) {
		return 0, session.ErrConflict
	}
	fail := s.failType == typ
	if fail && !s.commitOnError {
		return 0, errors.New("fixture append fault")
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return 0, err
	}
	seq := before + 1
	s.events = append(s.events, session.Event{Seq: seq, Type: typ, TS: time.Now().UTC(), Data: raw})
	if fail {
		return 0, errors.New("fixture commit ACK lost")
	}
	return seq, nil
}
func (s *storeFixture) Close() error {
	s.closeOnce.Do(func() {
		if s.closeStarted != nil {
			close(s.closeStarted)
			<-s.closeRelease
		}
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
	})
	return s.closeErr
}
func (s *storeFixture) prefix() ([]session.Event, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]session.Event(nil), s.events...), s.closed
}

type repoFixture struct {
	store         *storeFixture
	claim         storage.ClaimedRun
	before        int64
	status        atomic.Int32
	probeFail     atomic.Bool
	finalFail     bool
	opens, finals atomic.Int32
	probeCalls    atomic.Int32
}

func (r *repoFixture) ExecutionStatus(ctx context.Context, c storage.ClaimedRun) (string, error) {
	r.probeCalls.Add(1)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if c != r.claim || r.probeFail.Load() {
		return "", storage.ErrExecution
	}
	if r.status.Load() == 1 {
		return run.CancelRequested, nil
	}
	return run.Running, nil
}
func (r *repoFixture) OpenBound(ctx context.Context, c storage.ClaimedRun) (session.Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c != r.claim {
		return nil, storage.ErrExecution
	}
	r.opens.Add(1)
	return r.store, nil
}
func (r *repoFixture) Finalize(ctx context.Context, c storage.ClaimedRun, e run.CompletionEvidence) (run.Snapshot, error) {
	r.finals.Add(1)
	if err := ctx.Err(); err != nil {
		return run.Snapshot{}, err
	}
	if r.finalFail {
		return run.Snapshot{}, errors.New("fixture final ACK lost")
	}
	prefix, closed := r.store.prefix()
	if r.opens.Load() > 0 && !closed {
		return run.Snapshot{}, errors.New("finalized before Store close")
	}
	if !e.ExecutorStopped || !e.CloseConfirmed {
		return run.Snapshot{}, errors.New("unconfirmed stop")
	}
	tail := prefix
	if len(tail) > 2 {
		tail = tail[len(tail)-2:]
	}
	status := run.Running
	if r.status.Load() == 1 {
		status = run.CancelRequested
	}
	status, reason, err := run.Completion(status, r.before, int64(len(prefix)), tail, e)
	if err != nil {
		return run.Snapshot{}, err
	}
	return run.Snapshot{ID: c.Binding.RunID, SessionID: c.SessionID, Status: status, Reason: &reason}, nil
}

type backendFixture struct {
	calls   atomic.Int32
	attempt func(context.Context, []schema.Message, []schema.ToolDefinition, int) (modelcall.Reply, error)
}

func (b *backendFixture) InputUpperBound(ctx context.Context, _ []schema.Message, _ []schema.ToolDefinition) (int, error) {
	return 5, ctx.Err()
}
func (b *backendFixture) GenerateBounded(ctx context.Context, m []schema.Message, tools []schema.ToolDefinition, output int) (modelcall.Reply, error) {
	b.calls.Add(1)
	if b.attempt != nil {
		return b.attempt(ctx, m, tools, output)
	}
	return modelcall.Reply{ResourcesClosed: true, UsageComplete: true, Message: &schema.Message{Role: schema.RoleAssistant, Content: "fixture done", Usage: &schema.Usage{PromptTokens: 2, CompletionTokens: 1}}}, nil
}
func executorFixture(t *testing.T, backend *backendFixture, edit func(*Config)) (*Executor, *repoFixture, *scheduler.CallSlots) {
	t.Helper()
	root := t.TempDir()
	work, trace := filepath.Join(root, "files"), filepath.Join(root, "private-trace")
	for _, dir := range []string{work, trace} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	claim := storage.ClaimedRun{SessionID: "s_fixture001", Owner: auth.Principal{TenantID: "fixture_tenant", UserID: "fixture_user"}, WorkDir: work, Model: "synthetic_protocol", Prompt: "fixture task", Binding: storage.RunBinding{RunID: "r_fixture001", DeploymentID: "fixture_deployment", InstanceID: "fixture_instance", Generation: "fixture_generation"}}
	s := &storeFixture{}
	appendEvent := func(typ string, data any) {
		if _, err := s.Append(context.Background(), int64(len(s.events)), typ, data); err != nil {
			t.Fatal(err)
		}
	}
	appendEvent(session.TypeSessionStart, session.SessionStart{ID: claim.SessionID, WorkDir: work, Model: claim.Model, FormatVersion: session.FormatVersion})
	appendEvent(session.TypeTurnStart, session.TurnStart{Turn: 1})
	appendEvent(session.TypeUserMessage, session.UserMessage{Content: "previous task"})
	appendEvent(session.TypeAssistantMessage, session.AssistantMessage{Phase: session.PhaseAction, Content: "previous response", Usage: &session.Usage{PromptTokens: 4, CompletionTokens: 3}})
	appendEvent(session.TypeTurnEnd, session.TurnEnd{Turn: 1, Reason: session.ReasonModelStopped})
	// A cumulative snapshot is not another assistant usage charge.
	appendEvent(session.TypeSessionEnd, session.SessionEnd{Reason: session.ReasonModelStopped, Usage: session.Usage{PromptTokens: 4, CompletionTokens: 3}})
	r := &repoFixture{store: s, claim: claim, before: int64(len(s.events))}
	slots, err := scheduler.NewCallSlots(scheduler.CallSlotLimits{Global: 2, PerTenant: 2, MaxWaiters: 2, PerTenantWaiters: 2, WaitTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	c := Config{MaxExecutors: 2, TokenAllowance: 100, MaxCalls: 5, MaxTurns: 2, MaxDuration: 5 * time.Second, PollInterval: 10 * time.Millisecond, OperationTimeout: time.Second, Main: modelcall.Spec{Backend: backend, OutputLimit: 5, Timeout: time.Second}}
	if edit != nil {
		edit(&c)
	}
	e, err := New(r, func(context.Context, storage.ClaimedRun) (Environment, error) {
		return Environment{Business: business.Business{Name: "executor_fixture"}, TraceDir: trace}, nil
	}, slots, c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	return e, r, slots
}
func waitFixture(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal("fixture did not reach expected lifecycle barrier")
	}
}

type resultFixture struct {
	out Outcome
	err error
}

func startFixture(e *Executor, ctx context.Context, c storage.ClaimedRun) <-chan resultFixture {
	done := make(chan resultFixture, 1)
	go func() { out, err := e.Execute(ctx, c); done <- resultFixture{out, err} }()
	return done
}
func receiveFixture(t *testing.T, ch <-chan resultFixture) resultFixture {
	t.Helper()
	select {
	case got := <-ch:
		return got
	case <-time.After(3 * time.Second):
		t.Fatal("executor did not join")
		return resultFixture{}
	}
}

func TestExecutorRealHarnessBoundHistoryAndCloseBeforeFinalize(t *testing.T) {
	b := &backendFixture{}
	b.attempt = func(_ context.Context, msgs []schema.Message, tools []schema.ToolDefinition, output int) (modelcall.Reply, error) {
		found := false
		for _, m := range msgs {
			if m.Content == "previous response" {
				found = true
			}
		}
		if !found || len(tools) != 0 || output != 5 {
			return modelcall.Reply{ResourcesClosed: true}, errors.New("derived history/limits lost")
		}
		return modelcall.Reply{ResourcesClosed: true, UsageComplete: true, Message: &schema.Message{Role: schema.RoleAssistant, Content: "fixture done", Usage: &schema.Usage{PromptTokens: 2, CompletionTokens: 1}}}, nil
	}
	e, r, slots := executorFixture(t, b, func(c *Config) { c.TokenAllowance = 10; c.SessionTokenCeiling = 17 })
	out, err := e.Execute(context.Background(), r.claim)
	if err != nil || out.StopService || out.Snapshot.Status != run.Succeeded || r.finals.Load() != 1 || b.calls.Load() != 1 || slots.State().Active != 0 {
		t.Fatal(out, err)
	}
	prefix, closed := r.store.prefix()
	if !closed || prefix[len(prefix)-2].Type != session.TypeTurnEnd {
		t.Fatal("missing real harness pair")
	}
	var end session.SessionEnd
	if prefix[len(prefix)-1].Decode(&end) != nil || end.Usage.PromptTokens != 6 || end.Usage.CompletionTokens != 4 {
		t.Fatal("baseline/usage doubled", end)
	}
}

func TestExecutorPreflightCancellationAndAuthorizationRejection(t *testing.T) {
	for _, mode := range []string{"durable", "caller", "denied"} {
		t.Run(mode, func(t *testing.T) {
			b := &backendFixture{}
			e, r, _ := executorFixture(t, b, nil)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "durable" {
				r.status.Store(1)
			}
			if mode == "caller" {
				cancel()
			}
			if mode == "denied" {
				e.authorize = func(context.Context, storage.ClaimedRun) (Environment, error) {
					return Environment{}, errors.New("current corpus permission revoked")
				}
			}
			out, err := e.Execute(ctx, r.claim)
			want := run.Interrupted
			if mode == "durable" {
				want = run.Canceled
			}
			if err == nil || out.StopService || out.Snapshot.Status != want || b.calls.Load() != 0 || r.opens.Load() != 0 || r.finals.Load() != 1 {
				t.Fatal(out, err)
			}
		})
	}
}

func TestExecutorPersistentCancelKeepsLeaseAndSessionUntilActualReturn(t *testing.T) {
	started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	b := &backendFixture{attempt: func(ctx context.Context, _ []schema.Message, _ []schema.ToolDefinition, _ int) (modelcall.Reply, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		<-release
		return modelcall.Reply{ResourcesClosed: true}, ctx.Err()
	}}
	e, r, slots := executorFixture(t, b, nil)
	var done <-chan resultFixture
	t.Cleanup(func() {
		once.Do(func() { close(release) })
		if done != nil {
			receiveFixture(t, done)
		}
	})
	done = startFixture(e, context.Background(), r.claim)
	waitFixture(t, started)
	if _, err := e.Execute(context.Background(), r.claim); !errors.Is(err, ErrBusy) {
		t.Fatal("duplicate session accepted", err)
	}
	r.status.Store(1)
	waitFixture(t, canceled)
	if _, closed := r.store.prefix(); closed || r.finals.Load() != 0 || slots.State().Active != 1 {
		t.Fatal("cancellation pretended to stop execution")
	}
	once.Do(func() { close(release) })
	got := receiveFixture(t, done)
	done = nil
	if got.err == nil || got.out.StopService || got.out.Snapshot.Status != run.Canceled || !got.out.Evidence.UserCanceled || slots.State().Active != 0 {
		t.Fatal(got)
	}
}

func TestExecutorShutdownJoinsActualModelReturnWithoutFinalizing(t *testing.T) {
	started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	b := &backendFixture{attempt: func(ctx context.Context, _ []schema.Message, _ []schema.ToolDefinition, _ int) (modelcall.Reply, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		<-release
		return modelcall.Reply{ResourcesClosed: true}, ctx.Err()
	}}
	e, r, slots := executorFixture(t, b, nil)
	var done <-chan resultFixture
	var closeDone chan error
	t.Cleanup(func() {
		once.Do(func() { close(release) })
		if done != nil {
			receiveFixture(t, done)
		}
		if closeDone != nil {
			<-closeDone
		}
	})
	done = startFixture(e, context.Background(), r.claim)
	waitFixture(t, started)
	closeDone = make(chan error, 1)
	go func() { closeDone <- e.Close() }()
	waitFixture(t, canceled)
	waitFixture(t, e.Done())
	select {
	case err := <-closeDone:
		closeDone = nil
		t.Fatal("Close returned before backend", err)
	default:
	}
	if r.finals.Load() != 0 || slots.State().Active != 1 {
		t.Fatal("shutdown released live ownership")
	}
	once.Do(func() { close(release) })
	got := receiveFixture(t, done)
	done = nil
	if !got.out.StopService || !errors.Is(got.err, ErrStopService) {
		t.Fatal(got)
	}
	if err := <-closeDone; err != nil {
		t.Fatal(err)
	}
	closeDone = nil
	if _, err := e.Execute(context.Background(), r.claim); !errors.Is(err, ErrStopped) {
		t.Fatal(err)
	}
}

func TestExecutorStoreCloseBarrierRetainsAuthorityProbeAndNoTerminalACK(t *testing.T) {
	e, r, slots := executorFixture(t, &backendFixture{}, nil)
	r.store.closeStarted, r.store.closeRelease = make(chan struct{}), make(chan struct{})
	var once sync.Once
	var done <-chan resultFixture
	t.Cleanup(func() {
		once.Do(func() { close(r.store.closeRelease) })
		if done != nil {
			receiveFixture(t, done)
		}
	})
	done = startFixture(e, context.Background(), r.claim)
	waitFixture(t, r.store.closeStarted)
	if r.finals.Load() != 0 || slots.State().Active != 0 {
		t.Fatal("Store closed too early or model lease retained after confirmed close")
	}
	r.probeFail.Store(true)
	waitFixture(t, e.Done())
	once.Do(func() { close(r.store.closeRelease) })
	got := receiveFixture(t, done)
	done = nil
	if !got.out.StopService || r.finals.Load() != 0 {
		t.Fatal("lost authority finalized", got)
	}
}

func TestExecutorPersistenceAndResourceUncertaintyStopsService(t *testing.T) {
	for _, mode := range []string{"write", "ambiguous write", "close", "resources", "final ACK"} {
		t.Run(mode, func(t *testing.T) {
			b := &backendFixture{}
			e, r, slots := executorFixture(t, b, nil)
			switch mode {
			case "write", "ambiguous write":
				r.store.failType = session.TypeSessionEnd
				r.store.commitOnError = mode == "ambiguous write"
			case "close":
				r.store.closeErr = errors.New("fixture close unconfirmed")
			case "resources":
				b.attempt = func(context.Context, []schema.Message, []schema.ToolDefinition, int) (modelcall.Reply, error) {
					return modelcall.Reply{}, modelcall.ErrResourcesUnconfirmed
				}
			case "final ACK":
				r.finalFail = true
			}
			out, err := e.Execute(context.Background(), r.claim)
			wantFinals := int32(0)
			if mode == "final ACK" {
				wantFinals = 1
			}
			if !out.StopService || !errors.Is(err, ErrStopService) || r.finals.Load() != wantFinals {
				t.Fatal(out, err, r.finals.Load())
			}
			if mode == "resources" && slots.State().Active != 1 {
				t.Fatal("unconfirmed resource lease released")
			}
			if e.Close() == nil {
				t.Fatal("uncertain cleanup reported healthy")
			}
		})
	}
}

func TestExecutorPlatformBudgetMapsRealHarnessErrorWithoutRewriting(t *testing.T) {
	for _, tc := range []struct {
		err, wantRun error
		want, finish string
	}{{modelcall.ErrOutputLimit, schema.ErrOutputLimit, "token_budget", "output_limit"}, {modelcall.ErrCallTimeout, modelcall.ErrCallTimeout, "execution_error", "timeout"}, {run.ErrCallBudget, schema.ErrCallBudget, "budget", "call_budget"}, {modelcall.ErrModelProtocol, modelcall.ErrModelProtocol, "execution_error", "model_error"}} {
		t.Run(tc.want, func(t *testing.T) {
			b := &backendFixture{attempt: func(context.Context, []schema.Message, []schema.ToolDefinition, int) (modelcall.Reply, error) {
				return modelcall.Reply{ResourcesClosed: true}, tc.err
			}}
			e, r, _ := executorFixture(t, b, nil)
			out, err := e.Execute(context.Background(), r.claim)
			if err == nil || !errors.Is(err, tc.wantRun) || out.StopService || out.Snapshot.Status != run.Failed || *out.Snapshot.Reason != tc.want {
				t.Fatal(out, err)
			}
			prefix, _ := r.store.prefix()
			var ending session.SessionEnd
			if prefix[len(prefix)-1].Decode(&ending) != nil || ending.Reason != session.ReasonError || ending.Run == nil || ending.Run.Reason != tc.finish {
				t.Fatal("platform rewrote kernel ending", ending)
			}
		})
	}
}

func TestExecutorThinkingSharesCallCountAndBaselineCeiling(t *testing.T) {
	b := &backendFixture{attempt: func(context.Context, []schema.Message, []schema.ToolDefinition, int) (modelcall.Reply, error) {
		return modelcall.Reply{ResourcesClosed: true, UsageComplete: true, Message: &schema.Message{Role: schema.RoleAssistant, Content: "fixture thought", Usage: &schema.Usage{}}}, nil
	}}
	e, r, _ := executorFixture(t, b, func(c *Config) { c.Thinking = true; c.MaxCalls = 1 })
	out, err := e.Execute(context.Background(), r.claim)
	if err == nil || out.Snapshot.Status != run.Failed || *out.Snapshot.Reason != "budget" || b.calls.Load() != 1 {
		t.Fatal(out, err)
	}
	b2 := &backendFixture{}
	e2, r2, _ := executorFixture(t, b2, func(c *Config) { c.SessionTokenCeiling = 7 })
	out, err = e2.Execute(context.Background(), r2.claim)
	if err == nil || out.StopService || out.Snapshot.Status != run.Interrupted || b2.calls.Load() != 0 {
		t.Fatal("exhausted baseline ran or reused old ending", out, err)
	}
}

func TestExecutorRunDeadlineAndLatePersistentCancel(t *testing.T) {
	t.Run("run deadline", func(t *testing.T) {
		b := &backendFixture{attempt: func(ctx context.Context, _ []schema.Message, _ []schema.ToolDefinition, _ int) (modelcall.Reply, error) {
			<-ctx.Done()
			return modelcall.Reply{ResourcesClosed: true}, ctx.Err()
		}}
		e, r, slots := executorFixture(t, b, func(c *Config) { c.MaxDuration = 100 * time.Millisecond })
		out, err := e.Execute(context.Background(), r.claim)
		if err == nil || out.StopService || out.Snapshot.Status != run.Failed || *out.Snapshot.Reason != "duration_budget" || slots.State().Active != 0 {
			t.Fatal(out, err)
		}
	})
	t.Run("cancel during successful close", func(t *testing.T) {
		e, r, _ := executorFixture(t, &backendFixture{}, nil)
		r.store.closeStarted, r.store.closeRelease = make(chan struct{}), make(chan struct{})
		var once sync.Once
		var done <-chan resultFixture
		t.Cleanup(func() {
			once.Do(func() { close(r.store.closeRelease) })
			if done != nil {
				receiveFixture(t, done)
			}
		})
		done = startFixture(e, context.Background(), r.claim)
		waitFixture(t, r.store.closeStarted)
		r.status.Store(1)
		once.Do(func() { close(r.store.closeRelease) })
		got := receiveFixture(t, done)
		done = nil
		if got.err != nil || got.out.Snapshot.Status != run.Succeeded || got.out.Evidence.UserCanceled {
			t.Fatal("late cancellation rewrote success", got)
		}
	})
}

// Real harness writes the boundary events itself. Completion may interpret the
// confirmed pair using independently observed errors, but never rewrite it.
func TestExecutorTurnBoundaryEndingMapsTrustedLimitWithoutRewriting(t *testing.T) {
	for _, tc := range []struct {
		name, ending, reason string
		usage                schema.Usage
		edit                 func(*Config)
		wantErr              error
	}{
		{"max turns", session.ReasonMaxTurns, "max_turns", schema.Usage{}, func(c *Config) { c.MaxTurns = 1 }, engine.ErrMaxTurnsExceeded},
		// B=7, Q=10. One complete 5+5 attempt reaches B+Q=17; the next
		// boundary stops before another model call, without double-billing B.
		{"token budget", session.ReasonBudget, "token_budget", schema.Usage{PromptTokens: 5, CompletionTokens: 5}, func(c *Config) { c.TokenAllowance = 10 }, engine.ErrBudgetExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &backendFixture{attempt: func(context.Context, []schema.Message, []schema.ToolDefinition, int) (modelcall.Reply, error) {
				u := tc.usage
				return modelcall.Reply{ResourcesClosed: true, UsageComplete: true, Message: &schema.Message{Role: schema.RoleAssistant, Usage: &u, ToolCalls: []schema.ToolCall{{ID: "fixture_call", Name: "unknown_tool", Arguments: json.RawMessage(`{}`)}}}}, nil
			}}
			e, r, slots := executorFixture(t, b, tc.edit)
			out, err := e.Execute(context.Background(), r.claim)
			if !errors.Is(err, tc.wantErr) || out.StopService || out.Snapshot.Status != run.Failed || out.Snapshot.Reason == nil || *out.Snapshot.Reason != tc.reason {
				t.Fatal(out, err)
			}
			if b.calls.Load() != 1 || r.finals.Load() != 1 || slots.State().Active != 0 || !out.Evidence.CloseConfirmed {
				t.Fatal("boundary retried or finalized before resources closed", out, b.calls.Load(), r.finals.Load(), slots.State())
			}
			if out.Evidence.MaxTurnsReached != (tc.ending == session.ReasonMaxTurns) {
				t.Fatal("turn-limit proof did not match observed kernel error", out.Evidence)
			}
			prefix, closed := r.store.prefix()
			var turn session.TurnEnd
			var ending session.SessionEnd
			if !closed || len(prefix) < 2 || prefix[len(prefix)-2].Seq <= r.before || prefix[len(prefix)-2].Seq+1 != prefix[len(prefix)-1].Seq || prefix[len(prefix)-2].Decode(&turn) != nil || prefix[len(prefix)-1].Decode(&ending) != nil || turn.Reason != session.ReasonContinue || ending.Reason != tc.ending {
				t.Fatal("kernel boundary ending changed", turn, ending)
			}
		})
	}
}

func TestCompletionEvidenceTurnLimitRequiresTypedRunError(t *testing.T) {
	for _, tc := range []struct {
		runErr, controlErr error
		want               bool
	}{
		{engine.ErrMaxTurnsExceeded, nil, true},
		{errors.Join(engine.ErrMaxTurnsExceeded, errors.New("fixture wrapper")), nil, true},
		{nil, engine.ErrMaxTurnsExceeded, false},
		{errors.New("max_turns"), nil, false},
		{context.Canceled, nil, false},
		{nil, nil, false},
	} {
		e := completionEvidence(tc.runErr, tc.controlErr, nil, false, true, 0, 100)
		if e.MaxTurnsReached != tc.want || (e.MaxTurnsReached && !e.ExecutionFailed) {
			t.Fatal(e)
		}
	}
}

func TestCompletionEvidenceLateControlAndArithmetic(t *testing.T) {
	for _, tc := range []struct {
		runErr, control, cause error
		user                   bool
		budget                 string
		wantCanceled           bool
	}{
		{nil, nil, errRunDeadline, false, "", false}, // Completed before a cleanup deadline.
		{context.Canceled, nil, context.Canceled, false, "", false},
		{context.DeadlineExceeded, nil, errRunDeadline, false, "duration_budget", false},
		{context.Canceled, run.ErrCallBudget, errUserCanceled, true, "budget", false},
		{context.Canceled, context.Canceled, errUserCanceled, true, "", true},
		{errors.Join(context.Canceled, modelcall.ErrModelProtocol), context.Canceled, errUserCanceled, true, "", false},
		{errors.Join(context.Canceled, modelcall.ErrOutputLimit), context.Canceled, errUserCanceled, true, "token_budget", false},
	} {
		e := completionEvidence(tc.runErr, tc.control, tc.cause, tc.user, true, 0, 100)
		if e.BudgetReason != tc.budget || e.UserCanceled != tc.wantCanceled {
			t.Fatal(e)
		}
	}
	for _, u := range []session.Usage{{PromptTokens: -1}, {CompletionTokens: -1}, {PromptTokens: math.MaxInt, CompletionTokens: 1}} {
		if _, err := checkedUsageTotal(u); err == nil {
			t.Fatal("unsafe usage addition")
		}
	}
	if total, err := checkedUsageTotal(session.Usage{PromptTokens: 4, CompletionTokens: 3}); err != nil || total != 7 {
		t.Fatal(total, err)
	}
}

func TestExecutorEnvironmentCannotEnableSubagentOrWorkspaceTrace(t *testing.T) {
	e, r, _ := executorFixture(t, &backendFixture{}, nil)
	for _, env := range []Environment{{TraceDir: r.claim.WorkDir}, {TraceDir: filepath.Join(r.claim.WorkDir, "..")}, {TraceDir: "relative"}, {Business: business.Business{EnableSubagent: true}, TraceDir: filepath.Dir(r.claim.WorkDir)}} {
		if validateEnvironment(&env, r.claim.WorkDir) == nil {
			t.Fatal("unsafe execution environment")
		}
	}
	if _, err := New(nil, e.authorize, e.slots, e.config); !errors.Is(err, ErrConfig) {
		t.Fatal(err)
	}
	bad := r.claim
	bad.Binding.Generation = ""
	if _, err := e.Execute(context.Background(), bad); !errors.Is(err, ErrConfig) {
		t.Fatal(err)
	}
	// Input validation must not turn request paths into authority.
	bad = r.claim
	bad.SessionID = strings.Repeat("/", 20)
	if _, err := e.Execute(context.Background(), bad); !errors.Is(err, ErrConfig) {
		t.Fatal(err)
	}
}
