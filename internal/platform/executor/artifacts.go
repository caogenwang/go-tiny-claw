package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/observability"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

var ErrArtifactsUnconfirmed = errors.New("run artifact storage confirmation lost")

// Private seam for deterministic I/O/ACK/close barriers; production always uses
// the allocator. It is not an HTTP resource, fallback store or tool registry.
type artifactWriter interface {
	Write(context.Context, workspace.TraceAllocation, string, []byte) error
	Seal(context.Context, workspace.TraceAllocation) error
}

// Artifacts owns one prepared run capability, not the allocator/DB/permit. The
// Executor takes ownership even on a late/error authorization reply. Once bound,
// it cannot be reused by another execution. No host path or capability token is
// returned to a model. References do not imply an artifact download API exists.
type Artifacts struct {
	mu         sync.Mutex
	faultMu    sync.Mutex
	closing    atomic.Bool
	allocation workspace.TraceAllocation
	writer     artifactWriter
	bound      bool
	timeout    time.Duration
	stop       func(error)
	fault      error
	next       int
	finished   bool
	finishErr  error
}

func newArtifacts(a *workspace.TraceAllocator, allocation workspace.TraceAllocation) *Artifacts {
	return &Artifacts{allocation: allocation, writer: a}
}

func (a *Artifacts) bind(claim storage.ClaimedRun, timeout time.Duration, stop func(error)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.faultMu.Lock()
	defer a.faultMu.Unlock()
	// Publish the stop callback atomically with fault rejection: a concurrent
	// failure cannot slip between the check and installation of its stop target.
	if a.bound || a.closing.Load() || a.fault != nil || a.writer == nil || stop == nil || timeout <= 0 || timeout > 5*time.Second || a.allocation.Owner != claim.Owner || a.allocation.SessionID != claim.SessionID || a.allocation.RunID != claim.Binding.RunID || a.allocation.Token == "" {
		return ErrConfig
	}
	a.bound, a.timeout, a.stop = true, timeout, stop
	return nil
}

func (a *Artifacts) err() error {
	a.faultMu.Lock()
	defer a.faultMu.Unlock()
	return a.fault
}

func (a *Artifacts) fail(err error) error {
	a.faultMu.Lock()
	if a.fault == nil {
		a.fault = errors.Join(ErrArtifactsUnconfirmed, err)
	}
	fault, stop := a.fault, a.stop
	a.faultMu.Unlock()
	if stop != nil {
		stop(fault) // Stop admission and cancel main/summary BEFORE returning a result.
	}
	return fault
}

func (a *Artifacts) enter(ctx context.Context) error {
	if ctx == nil {
		return a.fail(ErrConfig)
	}
	if err := ctx.Err(); err != nil {
		return err // Cancellation before I/O is not an ambiguous storage ACK.
	}
	if !a.mu.TryLock() {
		return a.fail(workspace.ErrBusy) // No unbounded wait queue or automatic retry.
	}
	if !a.bound || a.closing.Load() {
		a.mu.Unlock()
		return a.fail(ErrStopped)
	}
	if err := a.err(); err != nil {
		a.mu.Unlock()
		return err
	}
	return nil
}

func (a *Artifacts) write(ctx context.Context, name string, data []byte) error {
	err := a.writer.Write(ctx, a.allocation, name, data)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return a.fail(err)
	}
	return a.err() // A concurrent storage fault cannot publish a successful reference.
}

// spill only runs for oversized tool output. The caller's tool name is never a
// path component; numbering is local, fixed and bounded by the allocator's cap.
func (a *Artifacts) spill(ctx context.Context, _ string, output string) (string, error) {
	if err := a.enter(ctx); err != nil {
		return "", err
	}
	defer a.mu.Unlock()
	if a.next >= 32 {
		return "", a.fail(workspace.ErrQuota)
	}
	a.next++
	name := fmt.Sprintf("output_%06d.txt", a.next)
	op, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	if err := a.write(op, name, []byte(output)); err != nil {
		return "", err
	}
	return "artifact:" + a.allocation.RunID + "/" + name, nil
}

type traceArtifact struct {
	Scope     string              `json:"scope"`
	RunID     string              `json:"run_id"`
	SessionID string              `json:"session_id"`
	BeforeSeq int64               `json:"before_seq"`
	StartSeq  int64               `json:"start_seq,omitempty"`
	EndSeq    int64               `json:"end_seq,omitempty"`
	Span      *observability.Span `json:"span"`
}

// trace deliberately does not accept the harness's whole-session Span. It reads
// the SAME authoritative Session and derives only the confirmed new interval.
// JSON encoding may allocate temporary memory; Write bounds actual artifact bytes,
// not RSS, disk overhead or an uncooperative filesystem's blocking time.
func (a *Artifacts) trace(ctx context.Context, sess *session.Session, before int64) error {
	if err := a.enter(ctx); err != nil {
		return err
	}
	defer a.mu.Unlock()
	op, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	if sess == nil || sess.ID != a.allocation.SessionID || before < 1 {
		return a.fail(ErrConfig)
	}
	events, err := sess.Events(op)
	if err != nil {
		return a.fail(err)
	}
	if int64(len(events)) < before {
		return a.fail(session.ErrInvalidRange)
	}
	for i, ev := range events {
		if ev.Seq != int64(i)+1 {
			return a.fail(session.ErrInvalidRange)
		}
	}
	interval := events[int(before):]
	record := traceArtifact{Scope: "run_event_interval", RunID: a.allocation.RunID,
		SessionID: a.allocation.SessionID, BeforeSeq: before, Span: observability.DeriveTrace(interval)}
	if len(interval) > 0 {
		record.StartSeq, record.EndSeq = interval[0].Seq, interval[len(interval)-1].Seq
	}
	data, err := json.Marshal(record)
	if err != nil {
		return a.fail(err)
	}
	return a.write(op, "trace.json", data)
}

// finish first blocks new writes and joins an active callback. Seal is attempted
// only after actual model/Store closure AND confirmed artifact writes. It never
// refunds, deletes, retries or proves a database terminal state. Kept private so
// HTTP callers cannot manufacture a close confirmation.
func (a *Artifacts) finish(closed bool) error {
	a.closing.Store(true)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.finished {
		return a.finishErr
	}
	a.finished = true
	if err := a.err(); err != nil {
		a.finishErr = err
		return err
	}
	if !closed {
		return nil // Keep the ready allocation; an unconfirmed resource must not seal.
	}
	if !a.bound {
		a.finishErr = a.fail(ErrConfig)
		return a.finishErr
	}
	op, cancel := context.WithTimeout(context.Background(), a.timeout)
	defer cancel()
	err := a.writer.Seal(op, a.allocation)
	if err == nil {
		err = op.Err()
	}
	if err == nil {
		err = a.err()
	}
	if err != nil {
		a.finishErr = a.fail(err)
	}
	return a.finishErr
}
