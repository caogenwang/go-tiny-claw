package run

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

func TestCallBudgetSharedMainSummaryAndUnknownUsage(t *testing.T) {
	b, err := NewCallBudget(20, 5)
	if err != nil {
		t.Fatal(err)
	}
	main, err := b.Reserve(5, 5)
	if err != nil {
		t.Fatal(err)
	}
	if err := main.Settle(&schema.Usage{PromptTokens: 5, CompletionTokens: 2}, nil); err != nil {
		t.Fatal(err)
	}
	summary, err := b.Reserve(5, 5)
	if err != nil {
		t.Fatal(err)
	}
	if err := summary.Settle(nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := b.State(); got.ChargedTokens != 17 || got.Calls != 2 || got.Blocked {
		t.Fatal(got)
	}
	if _, err := b.Reserve(5, 5); !errors.Is(err, ErrCallBudget) {
		t.Fatal("unknown usage refunded", err)
	}
	if err := main.Settle(&schema.Usage{}, nil); !errors.Is(err, ErrCallSettled) {
		t.Fatal("duplicate settlement", err)
	}
	if b.State().ChargedTokens != 17 {
		t.Fatal("duplicate settlement changed allowance")
	}
}

func TestCallBudgetFailuresKeepReserveAndZeroStillUsesCallLimit(t *testing.T) {
	b, _ := NewCallBudget(20, 2)
	r, err := b.Reserve(5, 5)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Settle(&schema.Usage{}, context.Canceled); err != nil {
		t.Fatal(err)
	}
	if b.State().ChargedTokens != 10 {
		t.Fatal("failed attempt refunded")
	}
	r, err = b.Reserve(5, 5)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Settle(&schema.Usage{}, nil); err != nil {
		t.Fatal(err)
	}
	if b.State().ChargedTokens != 10 {
		t.Fatal("explicit successful zero treated as missing")
	}
	if _, err := b.Reserve(1, 1); !errors.Is(err, ErrCallBudget) {
		t.Fatal("call count limit bypassed", err)
	}
}

func TestCallBudgetInvalidBoundsAndUsageLatch(t *testing.T) {
	for _, args := range [][2]int{{0, 1}, {1, 0}, {-1, 1}, {1, 10001}} {
		if _, err := NewCallBudget(args[0], args[1]); !errors.Is(err, ErrCallBound) {
			t.Fatal(args, err)
		}
	}
	b, _ := NewCallBudget(math.MaxInt, 10)
	for _, args := range [][2]int{{0, 1}, {1, 0}, {-1, 1}, {math.MaxInt, 1}} {
		if _, err := b.Reserve(args[0], args[1]); !errors.Is(err, ErrCallBound) {
			t.Fatal(args, err)
		}
	}
	for _, usage := range []schema.Usage{{PromptTokens: -1}, {CompletionTokens: -1}, {PromptTokens: 6}, {CompletionTokens: 6}} {
		b, _ := NewCallBudget(100, 10)
		r, err := b.Reserve(5, 5)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Settle(&usage, nil); !errors.Is(err, ErrCallUsage) {
			t.Fatal(usage, err)
		}
		if got := b.State(); !got.Blocked || got.ChargedTokens != 10 {
			t.Fatal(got)
		}
		if _, err := b.Reserve(1, 1); !errors.Is(err, ErrCallBudget) {
			t.Fatal("unreliable bound reused", err)
		}
	}
	var nilBudget *CallBudget
	if _, err := nilBudget.Reserve(1, 1); !errors.Is(err, ErrCallBound) {
		t.Fatal(err)
	}
}

func TestCallBudgetConcurrentReservationsAndSettlement(t *testing.T) {
	b, _ := NewCallBudget(10, 20)
	var accepted atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := b.Reserve(1, 1)
			if errors.Is(err, ErrCallBudget) {
				return
			}
			if err != nil {
				t.Error(err)
				return
			}
			accepted.Add(1)
			if err := r.Settle(nil, nil); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if accepted.Load() != 5 || b.State().ChargedTokens != 10 {
		t.Fatal(accepted.Load(), b.State())
	}

	b, _ = NewCallBudget(10, 1)
	r, _ := b.Reserve(5, 5)
	accepted.Store(0)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := r.Settle(&schema.Usage{PromptTokens: 1, CompletionTokens: 1}, nil)
			if err == nil {
				accepted.Add(1)
			} else if !errors.Is(err, ErrCallSettled) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if accepted.Load() != 1 || b.State().ChargedTokens != 2 {
		t.Fatal("duplicate refund", accepted.Load(), b.State())
	}
}
