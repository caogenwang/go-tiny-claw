package run

import (
	"encoding/json"
	"math"
	"testing"
	"time"
)

func TestRunTransitionsMatchContract(t *testing.T) {
	allowed := map[string]map[string]bool{
		Queued:          {Running: true, Canceled: true},
		Running:         {CancelRequested: true, Succeeded: true, Failed: true, Interrupted: true},
		CancelRequested: {Succeeded: true, Failed: true, Canceled: true, Interrupted: true},
	}
	states := []string{Queued, Running, CancelRequested, Succeeded, Failed, Canceled, Interrupted, "unknown"}
	for _, from := range states {
		for _, to := range states {
			if CanTransition(from, to) != allowed[from][to] {
				t.Fatalf("transition %s -> %s", from, to)
			}
		}
	}
}

func TestRunSnapshotSafeFieldsAndSequences(t *testing.T) {
	s := Snapshot{ID: "r_fixture001", SessionID: "s_fixture001", Version: "1", Status: Queued, CreatedAt: time.Unix(1, 0).UTC(), RecordedUsage: RecordedUsage{Completeness: "unknown"}}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil || len(fields) != 10 {
		t.Fatal(string(raw), err)
	}
	for _, key := range []string{"prompt", "workdir", "model", "tenant_id", "instance_id", "generation", "error"} {
		if _, ok := fields[key]; ok {
			t.Fatal("internal field exposed", key)
		}
	}
	for _, version := range []string{"0", "01", "-1", "9223372036854775808"} {
		bad := s
		bad.Version = version
		if bad.Validate() == nil {
			t.Fatal("invalid version", version)
		}
	}
	now := time.Unix(2, 0).UTC()
	reason := "user_canceled"
	s.Status, s.Reason, s.FinishedAt = Canceled, &reason, &now
	if s.Validate() != nil {
		t.Fatal("queued cancellation must have no range")
	}
	reason = "model_stopped"
	s.Status = Succeeded
	if s.Validate() == nil {
		t.Fatal("success without events")
	}
}

func TestSnapshotUnclaimedBusinessExpiry(t *testing.T) {
	finished := time.Unix(121, 0).UTC()
	reason := "duration_budget"
	s := Snapshot{ID: "r_fixture001", SessionID: "s_fixture001", Version: "2", Status: Failed,
		Reason: &reason, CreatedAt: time.Unix(1, 0).UTC(), FinishedAt: &finished, RecordedUsage: RecordedUsage{Completeness: "unknown"}}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	seq, tokens := "1", int64(0)
	for _, edit := range []func(*Snapshot){
		func(s *Snapshot) { s.Reason = nil },
		func(s *Snapshot) { s.FinishedAt = nil },
		func(s *Snapshot) { s.StartedAt = &s.CreatedAt },
		func(s *Snapshot) { s.EventRange.BeforeSeq = &seq },
		func(s *Snapshot) { s.EventRange.StartSeq, s.EventRange.EndSeq = &seq, &seq },
		func(s *Snapshot) {
			s.RecordedUsage = RecordedUsage{PromptTokens: &tokens, CompletionTokens: &tokens, Completeness: "partial"}
		},
	} {
		bad := s
		edit(&bad)
		if bad.Validate() == nil {
			t.Fatal("accepted unproven queue expiry", bad)
		}
	}
	for _, other := range []string{"max_turns", "token_budget", "budget", "execution_error"} {
		s.Reason = &other
		if s.Validate() == nil {
			t.Fatal("accepted unclaimed failure", other)
		}
	}
}

func TestSnapshotRejectsUnprovenStartAndUsage(t *testing.T) {
	now := time.Unix(2, 0).UTC()
	zeroTime := time.Time{}
	before, start, end := "1", "2", "3"
	zeroTokens := int64(0)
	reason := "model_stopped"
	base := Snapshot{ID: "r_fixture001", SessionID: "s_fixture001", Version: "2", Status: Succeeded, Reason: &reason, CreatedAt: time.Unix(1, 0).UTC(), StartedAt: &now, FinishedAt: &now, EventRange: EventRange{&before, &start, &end}, RecordedUsage: RecordedUsage{Completeness: "unknown"}}
	if err := base.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*Snapshot){
		func(s *Snapshot) { s.StartedAt = nil },
		func(s *Snapshot) { s.StartedAt = &zeroTime },
		func(s *Snapshot) {
			s.Status = Failed
			r := "execution_error"
			s.Reason = &r
			s.StartedAt = nil
			s.EventRange = EventRange{}
		},
		func(s *Snapshot) {
			s.Status = Queued
			s.Reason = nil
			s.StartedAt = nil
			s.FinishedAt = nil
			s.EventRange = EventRange{}
			s.RecordedUsage = RecordedUsage{PromptTokens: &zeroTokens, CompletionTokens: &zeroTokens, Completeness: "partial"}
		},
	} {
		bad := base
		mutate(&bad)
		if bad.Validate() == nil {
			t.Fatal("unproven start or usage accepted", bad)
		}
	}
}

func TestCumulativeBudgetNeverBecomesUnlimited(t *testing.T) {
	for _, tc := range []struct{ baseline, allowance, ceiling, want int }{
		{10, 20, 0, 30}, {10, 20, 25, 25}, {0, 1, 0, 1},
	} {
		got, err := CumulativeLimit(tc.baseline, tc.allowance, tc.ceiling)
		if err != nil || got != tc.want {
			t.Fatal(tc, got, err)
		}
	}
	for _, tc := range [][3]int{{-1, 1, 0}, {0, 0, 0}, {0, -1, 0}, {10, 1, 10}, {0, 1, -1}, {math.MaxInt, 1, 0}} {
		if n, err := CumulativeLimit(tc[0], tc[1], tc[2]); err == nil || n != 0 {
			t.Fatal("accepted invalid budget", tc, n, err)
		}
	}
}
