package scheduler

import (
	"context"
	"errors"
	"sync"
	"time"
)

var (
	ErrCallSlotsFull   = errors.New("model call waiting capacity exhausted")
	ErrCallSlotsClosed = errors.New("model call slots closed")
	ErrCallSlotsConfig = errors.New("invalid model call slot configuration")
)

type CallSlotLimits struct {
	Global, PerTenant            int
	MaxWaiters, PerTenantWaiters int
	WaitTimeout                  time.Duration
}

func (l CallSlotLimits) valid() bool {
	return l.Global > 0 && l.Global <= 10000 && l.PerTenant > 0 && l.PerTenant <= l.Global &&
		l.MaxWaiters >= 0 && l.MaxWaiters <= 100000 && l.PerTenantWaiters >= 0 && l.PerTenantWaiters <= l.MaxWaiters &&
		l.WaitTimeout > 0 && l.WaitTimeout <= time.Minute
}

type tenantCalls struct{ active, waiting int }

// CallSlots bounds main AND summary calls across runs. It checks both active
// limits atomically: a call waiting on its tenant does not occupy a global slot.
// It owns no worker goroutines. Task fairness lives in the durable run queue;
// these admission slots do not promise a separate FIFO ordering of model calls.
type CallSlots struct {
	mu              sync.Mutex
	limits          CallSlotLimits
	active, waiting int
	tenants         map[string]*tenantCalls
	changed         chan struct{}
	closed          bool
}

func NewCallSlots(limits CallSlotLimits) (*CallSlots, error) {
	if !limits.valid() {
		return nil, ErrCallSlotsConfig
	}
	return &CallSlots{limits: limits, tenants: make(map[string]*tenantCalls), changed: make(chan struct{})}, nil
}

// CallSlotState is bounded internal monitoring, not a public tenant/run DTO.
type CallSlotState struct{ Active, Waiting, Tenants int }

func (s *CallSlots) State() CallSlotState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return CallSlotState{s.active, s.waiting, len(s.tenants)}
}

// CallLease MUST remain held through Generate's return and any stream.Close.
// Canceling a context or closing CallSlots is not evidence that a backend stopped.
type CallLease struct {
	once   sync.Once
	slots  *CallSlots
	tenant string
}

func (s *CallSlots) available(t *tenantCalls) bool {
	return s.active < s.limits.Global && t.active < s.limits.PerTenant
}

func (s *CallSlots) prune(tenant string, t *tenantCalls) {
	if t.active == 0 && t.waiting == 0 {
		delete(s.tenants, tenant)
	}
}

func (s *CallSlots) notify() {
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *CallSlots) Acquire(ctx context.Context, tenant string) (*CallLease, error) {
	if s == nil || !s.limits.valid() || !ValidIdentifier(tenant) {
		return nil, ErrCallSlotsConfig
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	wait, cancel := context.WithTimeout(ctx, s.limits.WaitTimeout)
	defer cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrCallSlotsClosed
	}
	if err := wait.Err(); err != nil {
		return nil, err
	}
	t := s.tenants[tenant]
	if t == nil {
		t = &tenantCalls{}
	}
	if s.available(t) {
		s.tenants[tenant] = t
		s.active++
		t.active++
		return &CallLease{slots: s, tenant: tenant}, nil
	}
	if s.waiting >= s.limits.MaxWaiters || t.waiting >= s.limits.PerTenantWaiters {
	return nil, ErrCallSlotsFull
	}
	s.tenants[tenant] = t
	s.waiting++
	t.waiting++
	defer func() {
		s.waiting--
		t.waiting--
		s.prune(tenant, t)
	}()
	for {
		if s.closed {
			return nil, ErrCallSlotsClosed
		}
		if err := wait.Err(); err != nil {
			return nil, err
		}
		if s.available(t) {
			s.active++
			t.active++
			return &CallLease{slots: s, tenant: tenant}, nil
		}
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-wait.Done():
		case <-changed:
		}
		s.mu.Lock()
	}
}

func (l *CallLease) Close() error {
	if l == nil || l.slots == nil {
		return nil
	}
	l.once.Do(func() {
		s := l.slots
		s.mu.Lock()
		defer s.mu.Unlock()
		t := s.tenants[l.tenant]
		s.active--
		t.active--
		s.prune(l.tenant, t)
		s.notify()
	})
	return nil
}

// Close stops admission and wakes waiters, but does not release active leases.
// The executor must cancel AND join calls, close streams, then close each lease.
func (s *CallSlots) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		if s.changed != nil {
			s.notify()
		}
	}
	return nil
}
