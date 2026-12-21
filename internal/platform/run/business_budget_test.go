package run

import (
	"errors"
	"math"
	"testing"
	"time"
)

func TestBusinessBudgetStageCapsAndAbsoluteDeadline(t *testing.T) {
	accepted := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	root, route, child := BusinessAllowance{120, 8}, BusinessAllowance{25, 2}, BusinessAllowance{90, 5}
	b, err := NewBusinessBudget(accepted, time.Minute, root, route, child)
	if err != nil {
		t.Fatal(err)
	}
	cutoff := accepted.Add(time.Minute)
	for _, tc := range []struct {
		stage BusinessStage
		wait  time.Duration
		want  BusinessAllowance
	}{
		{BusinessRoute, 10 * time.Second, route},
		{BusinessReadOnly, 59 * time.Second, child},
	} {
		cap, deadline, err := b.ForStage(tc.stage, accepted.Add(tc.wait))
		if err != nil || cap != tc.want || !deadline.Equal(cutoff) {
			t.Fatalf("stage %v: cap=%+v deadline=%v err=%v", tc.stage, cap, deadline, err)
		}
		modelBudget, err := NewCallBudget(cap.Tokens, cap.Calls)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := modelBudget.Reserve(1, cap.Tokens); !errors.Is(err, ErrCallBudget) {
			t.Fatal("stage can spend beyond its share", err)
		}
	}
	for _, stage := range []BusinessStage{BusinessRoute, BusinessReadOnly} {
		for _, now := range []time.Time{cutoff, cutoff.Add(time.Second)} {
			cap, deadline, err := b.ForStage(stage, now)
			if !errors.Is(err, ErrBusinessDeadline) || cap != (BusinessAllowance{}) || !deadline.IsZero() {
				t.Fatalf("expired stage admitted: %v %+v %v %v", stage, cap, deadline, err)
			}
		}
	}
}

func TestBusinessBudgetRejectsInvalidAllocations(t *testing.T) {
	accepted := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		root, route, child BusinessAllowance
	}{
		{BusinessAllowance{10, 5}, BusinessAllowance{9, 2}, BusinessAllowance{2, 2}},
		{BusinessAllowance{10, 5}, BusinessAllowance{2, 3}, BusinessAllowance{5, 3}},
		{BusinessAllowance{10, 5}, BusinessAllowance{0, 2}, BusinessAllowance{5, 2}},
		{BusinessAllowance{10, 5}, BusinessAllowance{1, 2}, BusinessAllowance{5, 2}},
		{BusinessAllowance{10, 5}, BusinessAllowance{2, 2}, BusinessAllowance{5, 0}},
		{BusinessAllowance{10, maxBudgetCalls + 1}, BusinessAllowance{2, 2}, BusinessAllowance{5, 2}},
		{BusinessAllowance{math.MaxInt, 5}, BusinessAllowance{math.MaxInt, 2}, BusinessAllowance{2, 2}},
	} {
		if _, err := NewBusinessBudget(accepted, time.Second, tc.root, tc.route, tc.child); !errors.Is(err, ErrCallBound) {
			t.Fatalf("invalid allocation accepted: %+v", tc)
		}
	}
	root, route, child := BusinessAllowance{10, 5}, BusinessAllowance{2, 2}, BusinessAllowance{8, 3}
	if _, err := NewBusinessBudget(time.Time{}, time.Second, root, route, child); !errors.Is(err, ErrCallBound) {
		t.Fatal("missing acceptance time allowed", err)
	}
	if _, err := NewBusinessBudget(accepted, 0, root, route, child); !errors.Is(err, ErrCallBound) {
		t.Fatal("zero duration allowed", err)
	}
	valid, err := NewBusinessBudget(accepted, time.Second, root, route, child)
	if err != nil {
		t.Fatal("exact partition rejected", err)
	}
	if _, _, err := valid.ForStage(0, accepted); !errors.Is(err, ErrCallBound) {
		t.Fatal("unknown stage allowed", err)
	}
	if _, _, err := valid.ForStage(BusinessRoute, time.Time{}); !errors.Is(err, ErrCallBound) {
		t.Fatal("missing clock allowed", err)
	}
	valid.ReadOnly.Tokens++
	if _, _, err := valid.ForStage(BusinessRoute, accepted); !errors.Is(err, ErrCallBound) {
		t.Fatal("invalid stored child cap passed route check", err)
	}
}
