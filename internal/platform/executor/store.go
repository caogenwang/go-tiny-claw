package executor

import (
	"context"
	"errors"
	"math"
	"sync"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// trackedStore is not a history projection. It adds finite I/O contexts and
// latches persistence faults, including an Append whose commit is ambiguous.
// The callback immediately stops admission/cancels other local executions.
// Close joins actual Store.Close; no goroutine timeout can fake confirmation.
type trackedStore struct {
	store     session.Store
	timeout   time.Duration
	onFault   func(error)
	mu        sync.Mutex
	fault     error
	closeOnce sync.Once
	closeErr  error
}

var _ session.Store = (*trackedStore)(nil)

func newTrackedStore(s session.Store, timeout time.Duration, onFault func(error)) *trackedStore {
	return &trackedStore{store: s, timeout: timeout, onFault: onFault}
}
func (s *trackedStore) record(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	first := s.fault == nil
	if first {
		s.fault = err
	}
	s.mu.Unlock()
	if first && s.onFault != nil {
		s.onFault(err)
	}
}
func (s *trackedStore) Fault() error { s.mu.Lock(); defer s.mu.Unlock(); return s.fault }

func (s *trackedStore) Head(ctx context.Context) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	call, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	head, err := s.store.Head(call)
	if err == nil {
		err = call.Err()
	}
	if err == nil && head < 0 {
		err = session.ErrCorrupt
	}
	// Reads canceled by their caller are not an ambiguous write. An operation
	// timeout or any other database/protocol error still stops the service.
	if err != nil && !(ctx.Err() != nil && errors.Is(err, ctx.Err())) {
		s.record(err)
	}
	return head, err
}
func (s *trackedStore) ReadAfter(ctx context.Context, after int64, limit int) ([]session.Event, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	call, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	events, err := s.store.ReadAfter(call, after, limit)
	if err == nil {
		err = call.Err()
	}
	if err == nil {
		if after < 0 || limit < 1 || len(events) > limit {
			err = session.ErrCorrupt
		}
		seq := after
		for _, ev := range events {
			if seq == math.MaxInt64 || ev.Seq != seq+1 {
				err = session.ErrCorrupt
				break
			}
			seq = ev.Seq
		}
	}
	if err != nil && !(ctx.Err() != nil && errors.Is(err, ctx.Err())) {
		s.record(err)
	}
	return events, err
}
func (s *trackedStore) Append(ctx context.Context, expected int64, typ string, data any) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	} // No operation started.
	if err := s.Fault(); err != nil {
		return 0, err
	} // Never retry a poisoned writer.
	call, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	seq, err := s.store.Append(call, expected, typ, data)
	if err == nil {
		err = call.Err()
	}
	if err == nil && (expected < 0 || expected == math.MaxInt64 || seq != expected+1) {
		err = session.ErrCorrupt
	}
	s.record(err) // Even a canceled attempt may have committed: never retry it.
	return seq, err
}
func (s *trackedStore) Close() error {
	s.closeOnce.Do(func() { s.closeErr = s.store.Close(); s.record(s.closeErr) })
	return s.closeErr
}
