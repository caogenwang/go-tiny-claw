package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"
)

func waitForCallWaiters(t *testing.T, s *CallSlots, want int) {
	t.Helper()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	for {
		if s.State().Waiting == want {
			return
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatal("waiter state not reached", s.State(), want)
		}
	}
}

func TestCallSlotsTenantWaitDoesNotHoldGlobalCapacity(t *testing.T) {
	s, err := NewCallSlots(CallSlotLimits{Global: 2, PerTenant: 1, MaxWaiters: 2, PerTenantWaiters: 1, WaitTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	first, err := s.Acquire(context.Background(), "tenant_a")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		lease, err := s.Acquire(ctx, "tenant_a")
		if lease != nil {
			lease.Close()
		}
		finished <- err
	}()
	waitForCallWaiters(t, s, 1)
	other, err := s.Acquire(context.Background(), "tenant_b")
	if err != nil {
		t.Fatal("busy tenant occupied the other global slot", err)
	}
	defer other.Close()
	if _, err := s.Acquire(context.Background(), "tenant_a"); !errors.Is(err, ErrCallSlotsFull) {
		t.Fatal("tenant waiter cap bypassed", err)
	}
	if got := s.State(); got.Active != 2 || got.Waiting != 1 || got.Tenants != 2 {
		t.Fatal(got)
	}
	cancel()
	if err := <-finished; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	waitForCallWaiters(t, s, 0)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	if got := s.State(); got != (CallSlotState{}) {
		t.Fatal("lease or tenant leaked", got)
	}
}

func TestCallSlotsReleaseWakesWaiterAndCloseKeepsActiveLease(t *testing.T) {
	s, _ := NewCallSlots(CallSlotLimits{Global: 1, PerTenant: 1, MaxWaiters: 1, PerTenantWaiters: 1, WaitTimeout: 10 * time.Second})
	defer s.Close()
	first, err := s.Acquire(context.Background(), "tenant_a")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		lease *CallLease
		err   error
	}
	resultC := make(chan result, 1)
	go func() {
		lease, err := s.Acquire(ctx, "tenant_b")
		resultC <- result{lease, err}
	}()
	// Always reclaim a transferred lease, including on a fatal test before receive.
	var transferred *CallLease
	received := false
	defer func() {
		cancel()
		if !received {
			transferred = (<-resultC).lease
		}
		if transferred != nil {
			transferred.Close()
		}
	}()
	waitForCallWaiters(t, s, 1)
	if _, err := s.Acquire(context.Background(), "tenant_c"); !errors.Is(err, ErrCallSlotsFull) {
		t.Fatal("global waiter cap bypassed", err)
	}
	first.Close()
	r := <-resultC
	received, transferred = true, r.lease
	if r.err != nil || r.lease == nil {
		t.Fatal("released slot not claimed", r.err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if got := s.State(); got.Active != 1 || got.Waiting != 0 {
		t.Fatal("close released a live call", got)
	}
	if _, err := s.Acquire(context.Background(), "tenant_a"); !errors.Is(err, ErrCallSlotsClosed) {
		t.Fatal(err)
	}
	r.lease.Close()
	if got := s.State(); got != (CallSlotState{}) {
		t.Fatal(got)
	}
}

func TestCallSlotsCloseCancelsOnlyWaitingAdmission(t *testing.T) {
	s, _ := NewCallSlots(CallSlotLimits{Global: 1, PerTenant: 1, MaxWaiters: 1, PerTenantWaiters: 1, WaitTimeout: 10 * time.Second})
	defer s.Close()
	lease, err := s.Acquire(context.Background(), "tenant_a")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	finished := make(chan error, 1)
	go func() {
		p, err := s.Acquire(context.Background(), "tenant_b")
		if p != nil {
			p.Close()
		}
		finished <- err
	}()
	waitForCallWaiters(t, s, 1)
	s.Close()
	if err := <-finished; !errors.Is(err, ErrCallSlotsClosed) {
		t.Fatal(err)
	}
	if got := s.State(); got.Active != 1 || got.Waiting != 0 || got.Tenants != 1 {
		t.Fatal("active lease released or waiter leaked", got)
	}
}

func TestCallSlotsFiniteWaitAndConfig(t *testing.T) {
	s, _ := NewCallSlots(CallSlotLimits{Global: 1, PerTenant: 1, MaxWaiters: 1, PerTenantWaiters: 1, WaitTimeout: 100 * time.Millisecond})
	defer s.Close()
	lease, err := s.Acquire(context.Background(), "tenant_a")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if _, err := s.Acquire(context.Background(), "tenant_b"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("unbounded wait", err)
	}
	if got := s.State(); got.Waiting != 0 || got.Tenants != 1 {
		t.Fatal("timed-out tenant leaked", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Acquire(ctx, "tenant_a"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := s.Acquire(context.Background(), "../tenant"); !errors.Is(err, ErrCallSlotsConfig) {
		t.Fatal(err)
	}
	for _, limits := range []CallSlotLimits{
		{}, {Global: 1, PerTenant: 2, WaitTimeout: time.Second},
		{Global: 1, PerTenant: 1, MaxWaiters: 1, PerTenantWaiters: 2, WaitTimeout: time.Second},
		{Global: 1, PerTenant: 1, MaxWaiters: -1, WaitTimeout: time.Second},
	} {
		if _, err := NewCallSlots(limits); !errors.Is(err, ErrCallSlotsConfig) {
			t.Fatal(limits, err)
		}
	}
}
