package expense

import (
	"strings"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/travel/workflowrecord"
)

const MockSubmitted = "mock_submitted"

// SubmissionSnapshot freezes the checked case, evidence, and material/rule versions.
type SubmissionSnapshot struct {
	Scope
	Amount   AmountFinding    `json:"amount"`
	Approval *ApprovalFinding `json:"approval,omitempty"`
}

// Submission is the host-owned Mock expense state. Its transitions perform no I/O.
type Submission struct {
	Meta     workflowrecord.Meta `json:"meta"`
	Snapshot SubmissionSnapshot  `json:"snapshot"`
}

// NewSubmission takes a precheck draft already verified by Validate.
func NewSubmission(owner string, ref workflowrecord.Ref, outcome Outcome, now time.Time) (Submission, error) {
	meta := workflowrecord.Meta{Owner: owner, Ref: ref, Status: workflowrecord.AwaitingConfirmation}
	if err := meta.Check(owner, ref); err != nil {
		return Submission{}, err
	}
	if outcome.Kind != Draft || outcome.Reason != "evidence_and_rules_checked" || outcome.Amount == nil || len(outcome.Missing) != 0 {
		return Submission{}, workflowrecord.ErrPayload
	}
	snapshot := SubmissionSnapshot{Scope: outcome.Scope, Amount: *outcome.Amount, Approval: outcome.Approval}
	snapshot = snapshot.clone()
	if err := snapshot.check(); err != nil {
		return Submission{}, err
	}
	meta.Record("prepared", now)
	return Submission{Meta: meta, Snapshot: snapshot}, nil
}

func (s *Submission) Current() *workflowrecord.Meta { return &s.Meta }

func (s Submission) Payload() any { return s.Snapshot.clone() }

func (s SubmissionSnapshot) clone() SubmissionSnapshot {
	if s.Approval != nil {
		approval := *s.Approval
		s.Approval = &approval
	}
	return s
}

func (s SubmissionSnapshot) check() error {
	if strings.TrimSpace(s.CaseID) == "" || strings.TrimSpace(s.MaterialVersion) == "" || strings.TrimSpace(s.RuleVersion) == "" ||
		s.Amount.Currency != "CNY" || s.Amount.Fen <= 0 || s.Amount.Fen > 9_999_999_999 || !validFrozenEvidence(s.Amount.Evidence) {
		return workflowrecord.ErrPayload
	}
	// A verified draft has no approval finding if the applicable rules did not
	// require one. If present, it must identify a distinct, valid evidence line.
	if a := s.Approval; a != nil {
		parts := approvalLine.FindStringSubmatch("出差审批号：" + a.Number)
		if len(parts) != 2 || parts[1] != a.Number || !validFrozenEvidence(a.Evidence) || a.Evidence == s.Amount.Evidence {
			return workflowrecord.ErrPayload
		}
	}
	return nil
}

func validFrozenEvidence(e Evidence) bool {
	return strings.TrimSpace(e.Ref) != "" && e.Line > 0
}

// Confirm binds the first intent to the exact reviewed expense draft.
func (s *Submission) Confirm(actor string, ref workflowrecord.Ref, intentID string, now time.Time) (bool, error) {
	if err := s.Meta.Check(actor, ref); err != nil {
		return false, err
	}
	switch s.Meta.Status {
	case workflowrecord.Confirmed, workflowrecord.Unknown, MockSubmitted:
		if s.hasIntent() {
			return false, nil // Keep the original intent across confirmation retries.
		}
		return false, workflowrecord.ErrState
	case workflowrecord.AwaitingConfirmation:
		if s.Meta.Intent != nil || s.Meta.Receipt != nil || strings.TrimSpace(intentID) == "" {
			return false, workflowrecord.ErrState
		}
	default:
		return false, workflowrecord.ErrState
	}
	if err := s.Snapshot.check(); err != nil {
		return false, err
	}
	s.Meta.Intent = &workflowrecord.Intent{ID: intentID, Ref: ref}
	s.Meta.Status = workflowrecord.Confirmed
	s.Meta.Record("confirmed", now)
	return true, nil
}

// Begin claims the only send attempt. The host must persist this transition
// before calling the Mock downstream; an unknown result is never resent.
func (s *Submission) Begin(actor string, now time.Time) (bool, error) {
	if err := s.Meta.Check(actor, s.Meta.Ref); err != nil {
		return false, err
	}
	switch s.Meta.Status {
	case workflowrecord.Unknown, MockSubmitted:
		return false, nil
	case workflowrecord.Confirmed:
		if !s.hasIntent() || s.Meta.Receipt != nil {
			return false, workflowrecord.ErrState
		}
	default:
		return false, workflowrecord.ErrState
	}
	if err := s.Snapshot.check(); err != nil {
		return false, err
	}
	s.Meta.Status = workflowrecord.Unknown
	s.Meta.Record("submission_started", now)
	return true, nil
}

// Complete accepts only a matching receipt for a possible send.
func (s *Submission) Complete(actor string, receipt workflowrecord.Receipt, now time.Time) (bool, error) {
	if err := s.Meta.Check(actor, s.Meta.Ref); err != nil {
		return false, err
	}
	if s.Meta.Status != workflowrecord.Unknown && s.Meta.Status != MockSubmitted {
		return false, workflowrecord.ErrState
	}
	if !s.hasIntent() || receipt.Intent != *s.Meta.Intent || strings.TrimSpace(receipt.Number) == "" {
		return false, workflowrecord.ErrReceipt
	}
	if s.Meta.Status == MockSubmitted {
		if s.Meta.Receipt != nil && receipt == *s.Meta.Receipt {
			return false, nil
		}
		return false, workflowrecord.ErrReceipt
	}
	if s.Meta.Receipt != nil {
		return false, workflowrecord.ErrState
	}
	s.Meta.Receipt = &receipt
	s.Meta.Status = MockSubmitted
	s.Meta.Record(MockSubmitted, now)
	return true, nil
}

func (s *Submission) hasIntent() bool {
	return s.Meta.Intent != nil && strings.TrimSpace(s.Meta.Intent.ID) != "" && s.Meta.Intent.Ref == s.Meta.Ref
}
