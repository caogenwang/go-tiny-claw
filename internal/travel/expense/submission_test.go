package expense

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/travel/workflowrecord"
)

var (
	submissionTestRef = workflowrecord.Ref{ID: "expense-1", Version: 1, Snapshot: "draft-1"}
	submissionTestNow = time.Date(2027, 1, 5, 1, 0, 0, 0, time.UTC)
)

func validatedSubmissionOutcome(t *testing.T) Outcome {
	t.Helper()
	scope, m, rules, c := testEvidence()
	out, err := Validate(resultOf(t, m, rules, c), scope)
	if err != nil || out.Kind != Draft {
		t.Fatalf("Validate yielded %+v, %v", out, err)
	}
	return out
}

func newTestSubmission(t *testing.T) Submission {
	t.Helper()
	s, err := NewSubmission("alice", submissionTestRef, validatedSubmissionOutcome(t), submissionTestNow)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestNewSubmissionFreezesValidatedDraft(t *testing.T) {
	out := validatedSubmissionOutcome(t)
	s, err := NewSubmission("alice", submissionTestRef, out, submissionTestNow)
	if err != nil {
		t.Fatal(err)
	}
	approval := *out.Approval
	want := SubmissionSnapshot{Scope: out.Scope, Amount: *out.Amount, Approval: &approval}
	out.MaterialVersion = "m3"
	out.Amount.Fen++
	out.Amount.Evidence.Ref = "other"
	out.Approval.Number = "TR-1100"
	p := s.Payload().(SubmissionSnapshot)
	if !reflect.DeepEqual(p, want) {
		t.Fatalf("frozen snapshot = %+v, want %+v", p, want)
	}
	p.Amount.Fen++
	p.Approval.Evidence.Line++
	if got := s.Payload(); !reflect.DeepEqual(got, want) {
		t.Fatalf("payload copy modified snapshot: %+v", got)
	}
	if s.Current() != &s.Meta || s.Meta.Owner != "alice" || s.Meta.Ref != submissionTestRef || s.Meta.Status != workflowrecord.AwaitingConfirmation || s.Meta.Intent != nil || s.Meta.Receipt != nil {
		t.Fatalf("invalid initial metadata: %+v", s.Meta)
	}
}

func TestNewSubmissionRequiresValidatedEvidenceAndRules(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Materials, *Rules, *Candidate)
		kind   string
	}{
		{"evidence and rules checked", nil, Draft},
		{"approval not required", func(_ *Materials, r *Rules, c *Candidate) { r.RequiresApproval, c.Approval = false, nil }, Draft},
		{"amount evidence mismatch", func(_ *Materials, _ *Rules, c *Candidate) { c.Amount.Evidence.Line++ }, NeedsReview},
		{"above limit", func(_ *Materials, r *Rules, _ *Candidate) { r.LimitFen-- }, NeedsReview},
		{"required material missing", func(m *Materials, _ *Rules, _ *Candidate) {
			m.ApprovalInventory, m.Documents = "missing", m.Documents[:1]
		}, NeedsMaterials},
		{"rules unavailable", func(_ *Materials, r *Rules, _ *Candidate) { r.Version = "other" }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope, m, r, c := testEvidence()
			if tc.change != nil {
				tc.change(&m, &r, &c)
			}
			out, validateErr := Validate(resultOf(t, m, r, c), scope)
			if out.Kind != tc.kind || (validateErr != nil) != (tc.kind == "") {
				t.Fatalf("Validate yielded %+v, %v, want %s", out, validateErr, tc.kind)
			}
			s, err := NewSubmission("alice", submissionTestRef, out, submissionTestNow)
			if tc.kind == Draft {
				if err != nil || (s.Snapshot.Approval != nil) != r.RequiresApproval {
					t.Fatalf("NewSubmission yielded %+v, %v", s, err)
				}
			} else if !errors.Is(err, workflowrecord.ErrPayload) {
				t.Fatalf("NewSubmission error = %v, want ErrPayload", err)
			}
		})
	}
}

func TestSubmissionRechecksFrozenData(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*SubmissionSnapshot)
	}{
		{"no case", func(s *SubmissionSnapshot) { s.CaseID = "" }},
		{"no material version", func(s *SubmissionSnapshot) { s.MaterialVersion = "" }},
		{"no rule version", func(s *SubmissionSnapshot) { s.RuleVersion = "" }},
		{"nonpositive amount", func(s *SubmissionSnapshot) { s.Amount.Fen = 0 }},
		{"wrong currency", func(s *SubmissionSnapshot) { s.Amount.Currency = "USD" }},
		{"no amount evidence ref", func(s *SubmissionSnapshot) { s.Amount.Evidence.Ref = "" }},
		{"invalid evidence line", func(s *SubmissionSnapshot) { s.Amount.Evidence.Line = 0 }},
		{"invalid approval", func(s *SubmissionSnapshot) { s.Approval.Number = "TR-invalid" }},
		{"no approval evidence ref", func(s *SubmissionSnapshot) { s.Approval.Evidence.Ref = "" }},
		{"shared evidence line", func(s *SubmissionSnapshot) { s.Approval.Evidence = s.Amount.Evidence }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestSubmission(t)
			clean := s.Snapshot.clone()
			tc.change(&s.Snapshot)
			if changed, err := s.Confirm("alice", submissionTestRef, "intent-1", submissionTestNow); changed || !errors.Is(err, workflowrecord.ErrPayload) || s.Meta.Intent != nil || len(s.Meta.Events) != 1 {
				t.Fatalf("Confirm with invalid draft = %v, %v, meta %+v", changed, err, s.Meta)
			}
			s.Snapshot = clean
			if changed, err := s.Confirm("alice", submissionTestRef, "intent-1", submissionTestNow); !changed || err != nil {
				t.Fatalf("Confirm with valid draft = %v, %v", changed, err)
			}
			tc.change(&s.Snapshot)
			if changed, err := s.Begin("alice", submissionTestNow); changed || !errors.Is(err, workflowrecord.ErrPayload) || s.Meta.Status != workflowrecord.Confirmed || len(s.Meta.Events) != 2 {
				t.Fatalf("Begin with invalid draft = %v, %v, meta %+v", changed, err, s.Meta)
			}
		})
	}
}

func TestSubmissionRevisionRejectsPriorConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		revise func(*Scope, *Rules)
	}{
		{"new material version", func(s *Scope, _ *Rules) { s.MaterialVersion = "m3" }},
		{"new rule version", func(s *Scope, r *Rules) { s.RuleVersion, r.Version = "r3", "r3" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prior := newTestSubmission(t)
			scope, m, rules, candidate := testEvidence()
			tc.revise(&scope, &rules)
			m.Scope, candidate.Scope = scope, scope
			out, err := Validate(resultOf(t, m, rules, candidate), scope)
			if err != nil || out.Kind != Draft {
				t.Fatalf("Validate revised draft = %+v, %v", out, err)
			}
			newRef := workflowrecord.Ref{ID: submissionTestRef.ID, Version: submissionTestRef.Version + 1, Snapshot: "draft-2"}
			s, err := NewSubmission("alice", newRef, out, submissionTestNow)
			if err != nil || s.Snapshot.Scope != scope || s.Snapshot.Scope == prior.Snapshot.Scope {
				t.Fatalf("NewSubmission revised draft = %+v, %v", s, err)
			}
			for _, tc := range []struct {
				name, actor string
				ref         workflowrecord.Ref
				wantErr     error
			}{
				{"wrong actor before ref", "bob", workflowrecord.Ref{}, workflowrecord.ErrActor},
				{"prior version", "alice", submissionTestRef, workflowrecord.ErrVersion},
				{"prior snapshot", "alice", workflowrecord.Ref{ID: newRef.ID, Version: newRef.Version, Snapshot: submissionTestRef.Snapshot}, workflowrecord.ErrVersion},
				{"other instance", "alice", workflowrecord.Ref{ID: "other", Version: newRef.Version, Snapshot: newRef.Snapshot}, workflowrecord.ErrVersion},
			} {
				t.Run(tc.name, func(t *testing.T) {
					if changed, err := s.Confirm(tc.actor, tc.ref, "prior-intent", submissionTestNow); changed || !errors.Is(err, tc.wantErr) || s.Meta.Intent != nil || len(s.Meta.Events) != 1 {
						t.Fatalf("Confirm = %v, %v, meta %+v; want unchanged, %v", changed, err, s.Meta, tc.wantErr)
					}
				})
			}
			if changed, err := s.Confirm("alice", newRef, "new-intent", submissionTestNow); !changed || err != nil {
				t.Fatalf("Confirm new draft = %v, %v", changed, err)
			}
		})
	}
}

func TestSubmissionSingleIntentAndMatchingReceipt(t *testing.T) {
	s := newTestSubmission(t)
	ref, now := submissionTestRef, submissionTestNow
	intent := workflowrecord.Intent{ID: "intent-1", Ref: ref}
	receipt := workflowrecord.Receipt{Intent: intent, Number: "mock-expense-1"}
	assert := func(label string, changed bool, err error, wantChanged bool, wantErr error, status string, events int) {
		t.Helper()
		if changed != wantChanged || !errors.Is(err, wantErr) || s.Meta.Status != status || len(s.Meta.Events) != events {
			t.Fatalf("%s = %v, %v; meta %+v; want %v, %v, %s, %d events", label, changed, err, s.Meta, wantChanged, wantErr, status, events)
		}
	}
	changed, err := s.Begin("alice", now)
	assert("begin before confirm", changed, err, false, workflowrecord.ErrState, workflowrecord.AwaitingConfirmation, 1)
	changed, err = s.Confirm("alice", ref, " ", now)
	assert("confirm without intent ID", changed, err, false, workflowrecord.ErrState, workflowrecord.AwaitingConfirmation, 1)
	changed, err = s.Confirm("alice", ref, intent.ID, now)
	assert("confirm", changed, err, true, nil, workflowrecord.Confirmed, 2)
	changed, err = s.Confirm("alice", ref, "new-id", now)
	assert("repeat confirm", changed, err, false, nil, workflowrecord.Confirmed, 2)
	changed, err = s.Complete("alice", receipt, now)
	assert("complete before begin", changed, err, false, workflowrecord.ErrState, workflowrecord.Confirmed, 2)
	changed, err = s.Begin("bob", now)
	assert("begin after actor change", changed, err, false, workflowrecord.ErrActor, workflowrecord.Confirmed, 2)
	changed, err = s.Begin("alice", now)
	assert("begin", changed, err, true, nil, workflowrecord.Unknown, 3)
	body, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	frozen := s.Payload()
	s = Submission{}
	if err := json.Unmarshal(body, &s); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(s.Payload(), frozen) {
		t.Fatalf("round trip changed frozen draft: %+v", s.Payload())
	}
	later := now.Add(time.Hour)
	changed, err = s.Confirm("alice", ref, "another-id", later)
	assert("repeat confirm while unknown", changed, err, false, nil, workflowrecord.Unknown, 3)
	changed, err = s.Begin("alice", later)
	assert("repeat begin while unknown", changed, err, false, nil, workflowrecord.Unknown, 3)
	changed, err = s.Complete("bob", receipt, later)
	assert("complete with wrong actor", changed, err, false, workflowrecord.ErrActor, workflowrecord.Unknown, 3)
	for _, bad := range []workflowrecord.Receipt{
		{Intent: workflowrecord.Intent{ID: "other", Ref: ref}, Number: receipt.Number},
		{Intent: workflowrecord.Intent{ID: intent.ID, Ref: workflowrecord.Ref{ID: ref.ID, Version: ref.Version, Snapshot: "other"}}, Number: receipt.Number},
		{Intent: intent},
	} {
		changed, err = s.Complete("alice", bad, later)
		assert("complete with mismatched receipt", changed, err, false, workflowrecord.ErrReceipt, workflowrecord.Unknown, 3)
	}
	changed, err = s.Complete("alice", receipt, later)
	assert("complete", changed, err, true, nil, MockSubmitted, 4)
	changed, err = s.Complete("alice", receipt, later)
	assert("repeat complete", changed, err, false, nil, MockSubmitted, 4)
	changed, err = s.Complete("alice", workflowrecord.Receipt{Intent: intent, Number: "other"}, later)
	assert("replace recorded receipt", changed, err, false, workflowrecord.ErrReceipt, MockSubmitted, 4)
	changed, err = s.Confirm("alice", ref, "another-id", later)
	assert("repeat confirm after success", changed, err, false, nil, MockSubmitted, 4)
	changed, err = s.Begin("alice", later)
	assert("repeat begin after success", changed, err, false, nil, MockSubmitted, 4)
	if *s.Meta.Intent != intent || *s.Meta.Receipt != receipt {
		t.Fatalf("immutable intent or receipt was replaced: %+v", s.Meta)
	}
	wantEvents := []workflowrecord.Audit{
		{Action: "prepared", At: now, Ref: ref}, {Action: "confirmed", At: now, Ref: ref},
		{Action: "submission_started", At: now, Ref: ref}, {Action: MockSubmitted, At: later, Ref: ref},
	}
	if !reflect.DeepEqual(s.Meta.Events, wantEvents) {
		t.Fatalf("audit = %+v, want %+v", s.Meta.Events, wantEvents)
	}
}
