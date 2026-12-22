package executor

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
)

var (
	ErrClaimUnconfirmed          = errors.New("queue claim unconfirmed; stop without retry")
	ErrWorkerOutcome             = errors.New("claimed execution returned no confirmed terminal outcome")
	errBusinessExpiryUnconfirmed = errors.New("business queue expiry unconfirmed; stop without retry")
)

// Queue is trusted persistence, not an in-memory backlog. ClaimNext transfers
// execution material only after its short transaction confirms. A failed call
// may have committed: no retry, requeue, or invented terminal ACK is allowed.
// Implementations must honor ctx. An uncooperative call is joined, not detached.
type Queue interface {
	ClaimNext(context.Context, storage.ExecutionLimits) (*storage.ClaimedRun, error)
}

// Business queue expiry owns no execution resources. It must run while the
// fixed execution tokens are all occupied, including when intake is disabled.
type businessQueueExpiry interface {
	ExpireBusinessQueue(context.Context) error
}

type WorkerConfig struct {
	Concurrency                    int
	Limits                         storage.ExecutionLimits
	PollInterval, OperationTimeout time.Duration
}

// Worker exclusively owns Executor admission. Its fixed tokens include both
// in-flight ClaimNext and actual execution/cleanup; a claim never precedes local
// capacity acquisition. It borrows the DB/permit through the adapters.
type Worker struct {
	executor   *Executor
	queue      Queue
	config     WorkerConfig
	ctx        context.Context
	cancel     context.CancelFunc
	mu         sync.Mutex
	stopped    bool
	stopErr    error
	done       chan struct{}
	wake       chan struct{}
	capacity   chan struct{}
	calls      sync.WaitGroup // Pump and watcher keep Add safe while Close waits.
	transition sync.Mutex     // Claim versus terminal ACK/local admission release.
}

// NewWorker starts the bounded coordinator. serviceCtx MUST be a service
// lifecycle, never an HTTP request context. The owner must first register the
// instance/recover its known predecessor and provide production authorization.
// A successful bind is permanent: shutdown cannot detach a still-live worker.
func NewWorker(serviceCtx context.Context, executor *Executor, queue Queue, c WorkerConfig) (*Worker, error) {
	if serviceCtx == nil || serviceCtx.Err() != nil || executor == nil || queue == nil || c.Concurrency < 1 || c.Concurrency > executor.config.MaxExecutors || c.Limits.Global < 1 || c.Limits.Global > 10000 || c.Limits.PerTenant < 1 || c.Limits.PerTenant > c.Limits.Global || c.Concurrency > c.Limits.Global || c.PollInterval < 10*time.Millisecond || c.PollInterval > time.Second || c.OperationTimeout <= 0 || c.OperationTimeout > 5*time.Second {
		return nil, ErrConfig
	}
	executor.mu.Lock()
	defer executor.mu.Unlock()
	if executor.stopped {
		return nil, ErrStopped
	}
	if executor.worker != nil || len(executor.active) != 0 {
		return nil, ErrBusy
	}
	ctx, cancel := context.WithCancel(serviceCtx)
	w := &Worker{executor: executor, queue: queue, config: c, ctx: ctx, cancel: cancel, done: make(chan struct{}), wake: make(chan struct{}, 1), capacity: make(chan struct{}, c.Concurrency)}
	for i := 0; i < c.Concurrency; i++ {
		w.capacity <- struct{}{}
	}
	executor.worker = w
	var expiry businessQueueExpiry
	if x, ok := queue.(businessQueueExpiry); ok {
		expiry = x
		w.calls.Add(1)
	}
	w.calls.Add(2)
	go w.pump()
	go w.watch()
	if expiry != nil {
		go w.expireBusiness(expiry)
	}
	return w, nil
}

// Done is only an admission-stop signal. Close is the actual join.
func (w *Worker) Done() <-chan struct{} { return w.done }

// Notify coalesces wakeups after a confirmed submission/cancellation. It never
// accepts execution material and cannot create unbounded work or queue facts.
func (w *Worker) Notify() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.stopped {
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}
}

func (w *Worker) stop(err error) {
	w.mu.Lock()
	if !w.stopped {
		w.stopped = true
		w.cancel()
		close(w.done)
	}
	if err != ErrStopped && w.stopErr == nil {
		w.stopErr = err
	}
	w.mu.Unlock()
	w.executor.stop(err)
}

func (w *Worker) watch() {
	defer w.calls.Done()
	select {
	case <-w.ctx.Done():
	case <-w.executor.Done():
	case <-w.done:
	}
	w.stop(ErrStopped)
}

func (w *Worker) pump() {
	defer w.calls.Done()
	for {
		select {
		case <-w.done:
			return
		case <-w.ctx.Done():
			w.stop(ErrStopped)
			return
		case <-w.executor.Done():
			w.stop(ErrStopped)
			return
		case <-w.capacity:
		}
		// Cancellation can race with a ready capacity token. Do not initiate a
		// new transaction if stop is already visible; join any started one.
		w.mu.Lock()
		stopped := w.stopped || w.ctx.Err() != nil
		w.mu.Unlock()
		if stopped || w.executor.isStopped() {
			w.capacity <- struct{}{}
			return
		}
		claim, err := w.claim()
		if err != nil {
			w.capacity <- struct{}{}
			return // queueTransition already stopped admission.
		}
		if claim == nil {
			w.capacity <- struct{}{}
			if !w.wait() {
				return
			}
			continue
		}
		material := *claim
		w.mu.Lock()
		if w.stopped || w.ctx.Err() != nil {
			w.mu.Unlock()
			w.capacity <- struct{}{}
			return // Confirmed running ownership remains for startup recovery.
		}
		w.calls.Add(1)
		w.mu.Unlock()
		go w.execute(material)
	}
}

// A terminal transaction can commit before its ACK returns and local active
// admission is removed. Exclude claims across that window, or a legitimate next
// run of the same session could be claimed and then rejected with ErrBusy. This
// gate covers only short persistence/finalization, NEVER model/tool execution.
func (w *Worker) claim() (claim *storage.ClaimedRun, err error) {
	err = w.queueTransition(ErrClaimUnconfirmed, func(ctx context.Context) error {
		var err error
		claim, err = w.queue.ClaimNext(ctx, w.config.Limits)
		return err
	})
	return claim, err
}

func (w *Worker) queueTransition(unconfirmed error, apply func(context.Context) error) error {
	w.transition.Lock()
	defer w.transition.Unlock()
	if w.ctx.Err() != nil || w.executor.isStopped() {
		return nil // No operation started; not an ambiguous write.
	}
	// Shutdown seals admission, but an admitted transaction needs its own
	// deadline so service cancellation cannot invalidate a successful ACK.
	op, cancel := context.WithTimeout(context.WithoutCancel(w.ctx), w.config.OperationTimeout)
	defer cancel()
	if w.ctx.Err() != nil || op.Err() != nil {
		return nil
	}
	// Stop admission on timeout even if an adapter has not returned. Join the
	// actual call AND callback; cancellation is not a rollback ACK.
	deadlineDone := make(chan struct{})
	stopDeadline := context.AfterFunc(op, func() {
		w.stop(errors.Join(unconfirmed, op.Err()))
		close(deadlineDone)
	})
	err := apply(op)
	if !stopDeadline() {
		<-deadlineDone
	}
	if err == nil {
		err = op.Err() // Reject a late nil-error ACK.
	}
	if err != nil {
		// Seal admission before another claim or expiry can acquire transition.
		w.stop(errors.Join(unconfirmed, err))
	}
	return err
}

func (w *Worker) expireBusiness(queue businessQueueExpiry) {
	defer w.calls.Done()
	ticker := time.NewTicker(w.config.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-w.done:
			return
		case <-w.ctx.Done():
			return
		case <-ticker.C:
			if err := w.queueTransition(errBusinessExpiryUnconfirmed, queue.ExpireBusinessQueue); err != nil {
				return
			}
		}
	}
}

func (w *Worker) wait() bool {
	timer := time.NewTimer(w.config.PollInterval)
	defer timer.Stop()
	select {
	case <-w.done:
		return false
	case <-w.ctx.Done():
		w.stop(ErrStopped)
		return false
	case <-w.executor.Done():
		w.stop(ErrStopped)
		return false
	case <-w.wake:
		return true
	case <-timer.C:
		return true
	}
}

func (w *Worker) execute(claim storage.ClaimedRun) {
	defer w.calls.Done()
	defer func() { w.capacity <- struct{}{} }()
	out, err := w.executor.execute(w.ctx, claim, w)
	if w.executor.isStopped() {
		// Normal service stop intentionally skips Finalize. Preserve actual
		// infrastructure faults via executor.close, not this synthetic error.
		w.stop(ErrStopped)
		return
	}
	if out.StopService || !confirmedTerminal(out.Snapshot, claim) {
		w.stop(errors.Join(ErrWorkerOutcome, err))
	}
	// A confirmed failed/canceled/interrupted run is not a service fault.
	// Interrupted-session exclusion and fairness remain database decisions.
}

func confirmedTerminal(s run.Snapshot, claim storage.ClaimedRun) bool {
	terminal := s.Status == run.Succeeded || s.Status == run.Failed || s.Status == run.Canceled || s.Status == run.Interrupted
	return terminal && s.ID == claim.Binding.RunID && s.SessionID == claim.SessionID
}

// Close first seals claims, then joins actual claims/execution/Store cleanup.
// It never closes the DB/permit, requeues an uncertain claim, or detaches a
// blocked operation. Any resource-unconfirmed error still requires the outer
// lifecycle owner to retain authority; a returned error is not release proof.
func (w *Worker) Close() error {
	w.stop(ErrStopped)
	w.calls.Wait()
	executionErr := w.executor.close()
	w.mu.Lock()
	err := w.stopErr
	w.mu.Unlock()
	if err != nil {
		return errors.Join(ErrStopService, err, executionErr)
	}
	return executionErr
}
