package executor

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/modelcall"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// Synthetic queue only; production remains PostgreSQL. No retry/backlog is
// created by Worker. The fixture transfers each supplied claim at most once.
type queueFixture struct {
	mu      sync.Mutex
	claims  []storage.ClaimedRun
	calls   atomic.Int32
	limits  storage.ExecutionLimits
	attempt func(context.Context, storage.ExecutionLimits) (*storage.ClaimedRun, error)
}

func (q *queueFixture) ClaimNext(ctx context.Context, limits storage.ExecutionLimits) (*storage.ClaimedRun, error) {
	q.calls.Add(1)
	if q.attempt != nil {
		return q.attempt(ctx, limits)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.limits = limits
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(q.claims) == 0 {
		return nil, nil
	}
	claim := q.claims[0]
	q.claims = q.claims[1:]
	return &claim, nil
}

func workerConfigFixture() WorkerConfig {
	return WorkerConfig{Concurrency: 1, Limits: storage.ExecutionLimits{Global: 2, PerTenant: 1}, PollInterval: time.Second, OperationTimeout: time.Second}
}

func eventuallyWorkerFixture(t *testing.T, condition func() bool) {
	t.Helper()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()
	for !condition() {
		select {
		case <-ticker.C:
		case <-timeout.C:
			t.Fatal("worker did not reach expected state")
		}
	}
}

func workerErrorFixture(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(3 * time.Second):
		t.Fatal("worker join did not complete")
		return nil
	}
}

func TestWorkerCapacityBeforeClaimAndExclusiveExecutor(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	b := &backendFixture{attempt: func(context.Context, []schema.Message, []schema.ToolDefinition, int) (modelcall.Reply, error) {
		close(entered)
		<-release
		return modelcall.Reply{ResourcesClosed: true, UsageComplete: true, Message: &schema.Message{Role: schema.RoleAssistant, Content: "fixture complete", Usage: &schema.Usage{}}}, nil
	}}
	e, r, slots := executorFixture(t, b, nil)
	q := &queueFixture{claims: []storage.ClaimedRun{r.claim}}
	w, err := NewWorker(context.Background(), e, q, workerConfigFixture())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { once.Do(func() { close(release) }); w.Close() })
	waitFixture(t, entered)
	for i := 0; i < 10000; i++ {
		w.Notify()
	}
	if q.calls.Load() != 1 || slots.State().Active != 1 || r.finals.Load() != 0 || len(w.wake) > 1 {
		t.Fatal("claim preceded execution capacity or wakeups grew", q.calls.Load(), slots.State(), r.finals.Load())
	}
	if _, err := e.Execute(context.Background(), r.claim); !errors.Is(err, ErrBusy) {
		t.Fatal("external execution bypassed worker admission", err)
	}
	if _, err := NewWorker(context.Background(), e, q, workerConfigFixture()); !errors.Is(err, ErrBusy) {
		t.Fatal("second coordinator bound", err)
	}
	once.Do(func() { close(release) })
	eventuallyWorkerFixture(t, func() bool { return r.finals.Load() == 1 && q.calls.Load() >= 2 })
	_, closed := r.store.prefix()
	if !closed || slots.State().Active != 0 || b.calls.Load() != 1 {
		t.Fatal("next claim preceded actual cleanup", closed, slots.State(), b.calls.Load())
	}
	q.mu.Lock()
	limits := q.limits
	q.mu.Unlock()
	if limits != workerConfigFixture().Limits {
		t.Fatal("database limits lost", limits)
	}
}

type expiringQueueFixture struct {
	queueFixture
	sweep func(context.Context) error
}

func (q *expiringQueueFixture) ExpireBusinessQueue(ctx context.Context) error {
	return q.sweep(ctx)
}

func TestWorkerBusinessExpiryWithoutFreeExecutor(t *testing.T) {
	entered, swept := make(chan struct{}), make(chan struct{})
	b := &backendFixture{attempt: func(ctx context.Context, _ []schema.Message, _ []schema.ToolDefinition, _ int) (modelcall.Reply, error) {
		close(entered)
		<-ctx.Done()
		return modelcall.Reply{ResourcesClosed: true}, ctx.Err()
	}}
	e, r, slots := executorFixture(t, b, nil)
	var once sync.Once
	q := &expiringQueueFixture{queueFixture: queueFixture{claims: []storage.ClaimedRun{r.claim}}, sweep: func(context.Context) error {
		select {
		case <-entered:
			once.Do(func() { close(swept) })
		default:
		}
		return nil
	}}
	c := workerConfigFixture()
	c.PollInterval = 10 * time.Millisecond
	w, err := NewWorker(t.Context(), e, q, c)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	waitFixture(t, swept)
	if q.calls.Load() != 1 || slots.State().Active != 1 || r.finals.Load() != 0 {
		t.Fatal("expiry claimed work or altered the active execution")
	}
}

func TestWorkerUnconfirmedBusinessExpiryStopsAdmission(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(map[bool]string{false: "error", true: "late ACK"}[late], func(t *testing.T) {
			e, r, _ := executorFixture(t, &backendFixture{}, nil)
			var sweeps, claimsAtSweep atomic.Int32
			q := &expiringQueueFixture{}
			failure := errors.New("ambiguous expiry commit")
			q.sweep = func(ctx context.Context) error {
				sweeps.Add(1)
				claimsAtSweep.Store(q.calls.Load())
				if late {
					<-ctx.Done()
					return nil
				}
				return failure
			}
			c := workerConfigFixture()
			c.PollInterval, c.OperationTimeout = 10*time.Millisecond, 50*time.Millisecond
			w, err := NewWorker(t.Context(), e, q, c)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { w.Close() })
			waitFixture(t, w.Done())
			w.Notify()
			err = w.Close()
			want := failure
			if late {
				want = context.DeadlineExceeded
			}
			if !errors.Is(err, errBusinessExpiryUnconfirmed) || !errors.Is(err, want) || errors.Is(err, ErrClaimUnconfirmed) {
				t.Fatal("lost expiry failure", err)
			}
			if sweeps.Load() != 1 || claimsAtSweep.Load() != q.calls.Load() || r.opens.Load() != 0 {
				t.Fatal("worker continued after unconfirmed expiry")
			}
		})
	}
}

func TestWorkerNotifyAndPollingAreWakeupsNotQueueFacts(t *testing.T) {
	for _, notify := range []bool{true, false} {
		t.Run(map[bool]string{true: "notify", false: "poll compensation"}[notify], func(t *testing.T) {
			e, r, _ := executorFixture(t, &backendFixture{}, nil)
			q := &queueFixture{}
			c := workerConfigFixture()
			if !notify {
				c.PollInterval = 10 * time.Millisecond
			}
			w, err := NewWorker(context.Background(), e, q, c)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { w.Close() })
			eventuallyWorkerFixture(t, func() bool { return q.calls.Load() >= 1 })
			q.mu.Lock()
			q.claims = append(q.claims, r.claim)
			q.mu.Unlock()
			if notify {
				w.Notify()
			}
			eventuallyWorkerFixture(t, func() bool { return r.finals.Load() == 1 })
		})
	}
}

func TestWorkerExecutorCloseJoinsActualModelReturn(t *testing.T) {
	entered, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	b := &backendFixture{attempt: func(ctx context.Context, _ []schema.Message, _ []schema.ToolDefinition, _ int) (modelcall.Reply, error) {
		close(entered)
		<-ctx.Done()
		close(canceled)
		<-release
		return modelcall.Reply{ResourcesClosed: true}, ctx.Err()
	}}
	e, r, slots := executorFixture(t, b, nil)
	q := &queueFixture{claims: []storage.ClaimedRun{r.claim}}
	w, err := NewWorker(context.Background(), e, q, workerConfigFixture())
	if err != nil {
		t.Fatal(err)
	}
	var joined <-chan error
	t.Cleanup(func() {
		once.Do(func() { close(release) })
		if joined != nil {
			workerErrorFixture(t, joined)
		}
		w.Close()
	})
	waitFixture(t, entered)
	closing := make(chan error, 1)
	joined = closing
	go func() { closing <- e.Close() }()
	waitFixture(t, w.Done())
	waitFixture(t, canceled)
	select {
	case err := <-closing:
		joined = nil
		t.Fatal("close escaped real model", err)
	default:
	}
	_, closed := r.store.prefix()
	if closed || slots.State().Active != 1 || r.finals.Load() != 0 || q.calls.Load() != 1 {
		t.Fatal("shutdown released resources or claimed next task", closed, slots.State(), r.finals.Load(), q.calls.Load())
	}
	once.Do(func() { close(release) })
	err = workerErrorFixture(t, joined)
	joined = nil
	if err != nil {
		t.Fatal("normal shutdown became infrastructure failure", err)
	}
	_, closed = r.store.prefix()
	if !closed || slots.State().Active != 0 || r.finals.Load() != 0 {
		t.Fatal("shutdown did not join without terminal ACK")
	}
}

func TestWorkerDeadlineStopsAdmissionButJoinsUnconfirmedClaim(t *testing.T) {
	for _, mode := range []string{"error", "late success", "late empty"} {
		t.Run(mode, func(t *testing.T) {
			e, r, _ := executorFixture(t, &backendFixture{}, nil)
			entered, expired, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var once sync.Once
			q := &queueFixture{attempt: func(ctx context.Context, _ storage.ExecutionLimits) (*storage.ClaimedRun, error) {
				close(entered)
				<-ctx.Done()
				close(expired)
				<-release
				switch mode {
				case "error":
					return &r.claim, errors.New("fixture ambiguous commit")
				case "late success":
					return &r.claim, nil
				default:
					return nil, nil
				}
			}}
			c := workerConfigFixture()
			c.OperationTimeout = 20 * time.Millisecond
			w, err := NewWorker(context.Background(), e, q, c)
			if err != nil {
				t.Fatal(err)
			}
			var joined <-chan error
			t.Cleanup(func() {
				once.Do(func() { close(release) })
				if joined != nil {
					workerErrorFixture(t, joined)
				}
				w.Close()
			})
			waitFixture(t, entered)
			waitFixture(t, expired)
			waitFixture(t, w.Done()) // Deadline notification precedes actual Claim return.
			closing := make(chan error, 1)
			joined = closing
			go func() { closing <- e.Close() }()
			select {
			case err := <-closing:
				joined = nil
				t.Fatal("claim detached", err)
			default:
			}
			if r.opens.Load() != 0 || r.finals.Load() != 0 || q.calls.Load() != 1 {
				t.Fatal("uncertain claim executed/retried")
			}
			once.Do(func() { close(release) })
			err = workerErrorFixture(t, joined)
			joined = nil
			if !errors.Is(err, ErrStopService) || !errors.Is(err, ErrClaimUnconfirmed) {
				t.Fatal(err)
			}
		})
	}
}

func TestQueueTransitionShutdownDuringCommit(t *testing.T) {
	for _, commitErr := range []error{nil, errors.New("unconfirmed fixture commit")} {
		ctx, cancel := context.WithCancel(context.Background())
		// No pump, model, database or process: cancel synchronously inside the transaction.
		w := &Worker{ctx: ctx, cancel: cancel, done: make(chan struct{}), config: workerConfigFixture(),
			executor: &Executor{done: make(chan struct{})}}
		err := w.queueTransition(ErrClaimUnconfirmed, func(op context.Context) error {
			cancel()
			if _, bounded := op.Deadline(); !bounded {
				t.Error("unbounded queue operation")
			}
			if op.Err() != nil {
				t.Error("shutdown canceled an in-flight transaction")
			}
			return commitErr
		})
		cancel()
		if err != commitErr || errors.Is(w.stopErr, ErrClaimUnconfirmed) != (commitErr != nil) {
			t.Fatalf("commit=%v transition=%v stop=%v", commitErr, err, w.stopErr)
		}
		if err := w.queueTransition(ErrClaimUnconfirmed, func(context.Context) error {
			t.Fatal("started another transaction after shutdown")
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWorkerShutdownJoinsStartedClaim(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"confirmed", nil},
		{"unconfirmed", errors.New("claim commit failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &backendFixture{}
			e, r, _ := executorFixture(t, backend, nil)
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			q := &queueFixture{attempt: func(ctx context.Context, _ storage.ExecutionLimits) (*storage.ClaimedRun, error) {
				close(entered)
				<-release
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return &r.claim, tc.err
			}}
			w, err := NewWorker(t.Context(), e, q, workerConfigFixture())
			if err != nil {
				t.Fatal(err)
			}
			waitFixture(t, entered)
			closing := make(chan error, 1)
			go func() { closing <- w.Close() }()
			waitFixture(t, w.Done())
			w.Notify()
			select {
			case err := <-closing:
				t.Fatal("close returned before claim", err)
			default:
			}
			unblock()
			err = workerErrorFixture(t, closing)
			if !errors.Is(err, tc.err) || errors.Is(err, ErrClaimUnconfirmed) != (tc.err != nil) || errors.Is(err, ErrStopService) != (tc.err != nil) {
				t.Fatalf("commit=%v close=%v", tc.err, err)
			}
			if q.calls.Load() != 1 || r.opens.Load() != 0 || backend.calls.Load() != 0 || r.finals.Load() != 0 {
				t.Fatal("shutdown retried, executed or finalized a claim")
			}
		})
	}
}

func TestWorkerServiceContextCancellationDoesNotMeanUserCancel(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	b := &backendFixture{attempt: func(ctx context.Context, _ []schema.Message, _ []schema.ToolDefinition, _ int) (modelcall.Reply, error) {
		close(entered)
		<-ctx.Done()
		<-release
		return modelcall.Reply{ResourcesClosed: true}, ctx.Err()
	}}
	e, r, _ := executorFixture(t, b, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w, err := NewWorker(ctx, e, &queueFixture{claims: []storage.ClaimedRun{r.claim}}, workerConfigFixture())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { once.Do(func() { close(release) }); w.Close() })
	waitFixture(t, entered)
	cancel()
	waitFixture(t, w.Done())
	if r.status.Load() != 0 || r.finals.Load() != 0 {
		t.Fatal("service cancel became persistent user cancel")
	}
	once.Do(func() { close(release) })
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if r.finals.Load() != 0 {
		t.Fatal("shutdown fabricated terminal cancellation")
	}
}

// Multiplex immutable fixtures to exercise real concurrent harness execution.
type workerRepoFixture map[string]*repoFixture

func (m workerRepoFixture) ExecutionStatus(ctx context.Context, c storage.ClaimedRun) (string, error) {
	return m[c.SessionID].ExecutionStatus(ctx, c)
}
func (m workerRepoFixture) OpenBound(ctx context.Context, c storage.ClaimedRun) (session.Store, error) {
	return m[c.SessionID].OpenBound(ctx, c)
}
func (m workerRepoFixture) Finalize(ctx context.Context, c storage.ClaimedRun, e run.CompletionEvidence) (run.Snapshot, error) {
	return m[c.SessionID].Finalize(ctx, c, e)
}

func TestWorkerTwoSessionsUseBoundedParallelCapacity(t *testing.T) {
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	var once sync.Once
	b := &backendFixture{attempt: func(context.Context, []schema.Message, []schema.ToolDefinition, int) (modelcall.Reply, error) {
		entered <- struct{}{}
		<-release
		return modelcall.Reply{ResourcesClosed: true, UsageComplete: true, Message: &schema.Message{Role: schema.RoleAssistant, Usage: &schema.Usage{}}}, nil
	}}
	e, first, slots := executorFixture(t, b, nil)
	other, second, _ := executorFixture(t, b, nil)
	second.claim.SessionID, second.claim.Binding.RunID = "s_fixture002", "r_fixture002"
	second.store.events[0].Data, _ = json.Marshal(session.SessionStart{ID: second.claim.SessionID, WorkDir: second.claim.WorkDir, Model: second.claim.Model, FormatVersion: session.FormatVersion})
	e.repo = workerRepoFixture{first.claim.SessionID: first, second.claim.SessionID: second}
	auth := e.authorize
	e.authorize = func(ctx context.Context, c storage.ClaimedRun) (Environment, error) {
		if c.SessionID == first.claim.SessionID {
			return auth(ctx, c)
		}
		return other.authorize(ctx, c)
	}
	q := &queueFixture{claims: []storage.ClaimedRun{first.claim, second.claim}}
	c := workerConfigFixture()
	c.Concurrency = 2
	c.Limits.PerTenant = 2
	w, err := NewWorker(context.Background(), e, q, c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { once.Do(func() { close(release) }); w.Close() })
	waitFixture(t, entered)
	waitFixture(t, entered)
	if q.calls.Load() != 2 || slots.State().Active != 2 {
		t.Fatal("capacity was not parallel and bounded", q.calls.Load(), slots.State())
	}
	once.Do(func() { close(release) })
	eventuallyWorkerFixture(t, func() bool { return first.finals.Load() == 1 && second.finals.Load() == 1 && q.calls.Load() >= 3 })
	if b.calls.Load() != 2 || slots.State().Active != 0 {
		t.Fatal("parallel execution retried or leaked")
	}
}

func TestWorkerInvalidOrDuplicateClaimStopsWithoutRequeue(t *testing.T) {
	for _, duplicate := range []bool{false, true} {
		t.Run(map[bool]string{false: "invalid", true: "duplicate session"}[duplicate], func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			b := &backendFixture{attempt: func(ctx context.Context, _ []schema.Message, _ []schema.ToolDefinition, _ int) (modelcall.Reply, error) {
				close(entered)
				<-release
				return modelcall.Reply{ResourcesClosed: true}, ctx.Err()
			}}
			e, r, _ := executorFixture(t, b, nil)
			bad := r.claim
			q := &queueFixture{claims: []storage.ClaimedRun{bad}}
			c := workerConfigFixture()
			if duplicate {
				c.Concurrency = 2
				q.attempt = func(ctx context.Context, _ storage.ExecutionLimits) (*storage.ClaimedRun, error) {
					if q.calls.Load() == 2 {
						select {
						case <-entered:
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}
					return &r.claim, nil
				}
			} else {
				q.claims[0].Binding.RunID = "../invalid"
			}
			w, err := NewWorker(context.Background(), e, q, c)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { once.Do(func() { close(release) }); w.Close() })
			waitFixture(t, w.Done())
			once.Do(func() { close(release) })
			if err := w.Close(); !errors.Is(err, ErrStopService) || !errors.Is(err, ErrWorkerOutcome) {
				t.Fatal(err)
			}
			if r.finals.Load() != 0 || q.calls.Load() > 2 {
				t.Fatal("bad claimed task was retried/finalized")
			}
		})
	}
}

func TestWorkerConfigurationAndClosedExecutorRejectBeforeClaim(t *testing.T) {
	e, _, _ := executorFixture(t, &backendFixture{}, nil)
	q := &queueFixture{}
	for _, mode := range []string{"capacity", "global", "tenant", "poll", "timeout", "canceled context"} {
		t.Run(mode, func(t *testing.T) {
			c := workerConfigFixture()
			ctx := context.Background()
			switch mode {
			case "capacity":
				c.Concurrency = e.config.MaxExecutors + 1
			case "global":
				c.Limits.Global = 0
			case "tenant":
				c.Limits.PerTenant = c.Limits.Global + 1
			case "poll":
				c.PollInterval = 0
			case "timeout":
				c.OperationTimeout = 0
			case "canceled context":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			if _, err := NewWorker(ctx, e, q, c); !errors.Is(err, ErrConfig) {
				t.Fatal(err)
			}
		})
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := NewWorker(context.Background(), e, q, workerConfigFixture()); !errors.Is(err, ErrStopped) {
		t.Fatal(err)
	}
	if q.calls.Load() != 0 {
		t.Fatal("invalid configuration reached queue")
	}
}

func TestWorkerStoreCloseBarrierRetainsClaimCapacity(t *testing.T) {
	e, r, slots := executorFixture(t, &backendFixture{}, nil)
	r.store.closeStarted, r.store.closeRelease = make(chan struct{}), make(chan struct{})
	var once sync.Once
	q := &queueFixture{claims: []storage.ClaimedRun{r.claim}}
	w, err := NewWorker(context.Background(), e, q, workerConfigFixture())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { once.Do(func() { close(r.store.closeRelease) }); w.Close() })
	waitFixture(t, r.store.closeStarted)
	for i := 0; i < 1000; i++ {
		w.Notify()
	}
	if q.calls.Load() != 1 || r.finals.Load() != 0 || slots.State().Active != 0 {
		t.Fatal("cleanup capacity was treated as model capacity", q.calls.Load(), r.finals.Load(), slots.State())
	}
	once.Do(func() { close(r.store.closeRelease) })
	eventuallyWorkerFixture(t, func() bool { return r.finals.Load() == 1 && q.calls.Load() >= 2 })
}

type finalizeBarrierRepoFixture struct {
	*repoFixture
	started, release chan struct{}
}

func (r *finalizeBarrierRepoFixture) Finalize(ctx context.Context, c storage.ClaimedRun, e run.CompletionEvidence) (run.Snapshot, error) {
	snapshot, err := r.repoFixture.Finalize(ctx, c, e)
	close(r.started) // Simulate terminal commit before the ACK reaches executor.
	<-r.release
	return snapshot, err
}

func TestWorkerTerminalACKBarrierExcludesNextClaimUntilLocalRelease(t *testing.T) {
	e, r, _ := executorFixture(t, &backendFixture{}, nil)
	barrier := &finalizeBarrierRepoFixture{repoFixture: r, started: make(chan struct{}), release: make(chan struct{})}
	e.repo = barrier
	var once sync.Once
	q := &queueFixture{claims: []storage.ClaimedRun{r.claim}}
	c := workerConfigFixture()
	c.Concurrency = 2
	c.PollInterval = 10 * time.Millisecond
	w, err := NewWorker(context.Background(), e, q, c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { once.Do(func() { close(barrier.release) }); w.Close() })
	waitFixture(t, barrier.started)
	calls := q.calls.Load()
	w.Notify()
	// One token is in Finalize; the spare becomes a claim reservation waiting
	// on the transition gate. It must not reach persistence during the ACK gap.
	eventuallyWorkerFixture(t, func() bool { return len(w.capacity) == 0 })
	if q.calls.Load() != calls {
		t.Fatal("claim crossed terminal ACK/local admission gap", calls, q.calls.Load())
	}
	once.Do(func() { close(barrier.release) })
	eventuallyWorkerFixture(t, func() bool { return q.calls.Load() > calls })
}

func TestWorkerExecutionUncertaintyStopsQueueAndKeepsUnknownLease(t *testing.T) {
	for _, mode := range []string{"claim ACK", "resources", "finalize ACK"} {
		t.Run(mode, func(t *testing.T) {
			b := &backendFixture{}
			if mode == "resources" {
				b.attempt = func(context.Context, []schema.Message, []schema.ToolDefinition, int) (modelcall.Reply, error) {
					return modelcall.Reply{ResourcesClosed: false}, nil
				}
			}
			e, r, slots := executorFixture(t, b, nil)
			if mode == "finalize ACK" {
				r.finalFail = true
			}
			q := &queueFixture{claims: []storage.ClaimedRun{r.claim}}
			if mode == "claim ACK" {
				q.attempt = func(context.Context, storage.ExecutionLimits) (*storage.ClaimedRun, error) {
					return &r.claim, errors.New("fixture claim ACK lost")
				}
			}
			w, err := NewWorker(context.Background(), e, q, workerConfigFixture())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { w.Close() })
			waitFixture(t, w.Done())
			if err := w.Close(); !errors.Is(err, ErrStopService) {
				t.Fatal("executor fault was lost", err)
			}
			if q.calls.Load() != 1 {
				t.Fatal("queue continued after uncertainty", q.calls.Load())
			}
			if mode == "resources" && (slots.State().Active != 1 || r.finals.Load() != 0) {
				t.Fatal("unknown lease released or terminal ACK invented", slots.State(), r.finals.Load())
			}
		})
	}
}
