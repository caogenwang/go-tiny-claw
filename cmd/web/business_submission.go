package main

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/travel/expense"
	"github.com/caogenwang/go-tiny-claw/internal/travel/expensefixture"
	wr "github.com/caogenwang/go-tiny-claw/internal/travel/workflowrecord"
)

type submissionView struct {
	RunID       string                   `json:"run_id"`
	Status      string                   `json:"status"`
	Ref         *wr.Ref                  `json:"ref,omitempty"`
	DisplayName string                   `json:"display_name,omitempty"`
	Amount      *expense.AmountFinding   `json:"amount,omitempty"`
	Approval    *expense.ApprovalFinding `json:"approval,omitempty"`
	Number      string                   `json:"number,omitempty"`
}

// Only the versioned, in-memory Mock catalog is read under the grant lock.
// Rebuild the exact v1 snapshot without accepting candidate or client fields.
func checkedExpenseDraft(ctx context.Context, row *storage.MockWorkflow) (expense.SubmissionSnapshot, string, error) {
	var frozen expense.SubmissionSnapshot
	source, label, ok := expenseFixture(row.Grant)
	if !ok {
		return frozen, "", wr.ErrPayload
	}
	m, err := source.ReadMaterials(ctx, source.Scope)
	if err != nil {
		return frozen, "", err
	}
	rules, err := source.ReadRules(ctx, source.Scope.RuleVersion)
	if err != nil {
		return frozen, "", err
	}
	amount, approval := expensefixture.ExtractFields(m.Documents)
	if m.Scope != source.Scope || rules.Version != m.RuleVersion || !rules.RequiresApproval || m.ApprovalInventory != "present" || approval == nil || amount == nil || amount.Currency != rules.Currency || amount.Fen <= 0 || amount.Fen > rules.LimitFen {
		return frozen, "", wr.ErrPayload
	}
	frozen = expense.SubmissionSnapshot{Scope: m.Scope, Amount: *amount, Approval: approval}
	expected, err := json.Marshal(frozen)
	if err != nil || !bytes.Equal(row.Payload, expected) {
		return frozen, "", wr.ErrPayload
	}
	if row.Source != nil {
		public, err := json.Marshal(expenseProjection{Mock: true, Outcome: expense.Draft, Reason: "evidence_and_rules_checked", Amount: amount, Approval: approval})
		if err != nil || !bytes.Equal(row.Source.Data, public) {
			return frozen, "", session.ErrCorrupt
		}
	}
	return frozen, label, nil
}

func (v *submissionView) transition(ctx context.Context, req storage.MockRequest, ref wr.Ref, row *storage.MockWorkflow, now time.Time) (bool, json.RawMessage, error) {
	*v = submissionView{RunID: req.RunID, Status: "unavailable"}
	if !req.RequiresSelection || req.Capability != expenseCapability || req.Version != expenseVersion || req.Kind != "expense_precheck" {
		return false, nil, wr.ErrPayload
	}
	if row.Source != nil && len(row.Payload) == 0 && req.Action == "get" {
		return false, nil, nil
	}
	frozen, label, err := checkedExpenseDraft(ctx, row)
	if err != nil {
		return false, nil, err
	}
	actor := req.Owner.TenantID + ":" + req.Owner.UserID
	s := expense.Submission{Snapshot: frozen}
	var changed bool
	var send json.RawMessage
	if row.Source != nil {
		if req.Action == "get" {
			v.Status = "not_prepared"
			return false, nil, nil
		}
		if req.Action != "prepare" {
			return false, nil, wr.ErrState
		}
		token, e := auth.RandomToken()
		if e != nil {
			return false, nil, e
		}
		row.ID = "ex_" + token
	}
	// Include grant generation in addition to the material and rule versions.
	bound := append(append(row.Grant.Binding(), 0), row.Payload...)
	expected := bookingRef(req.RunID, row.ID, bound)
	if row.Source != nil {
		draft := expense.Outcome{Scope: frozen.Scope, Kind: expense.Draft, Reason: "evidence_and_rules_checked", Amount: &frozen.Amount, Approval: frozen.Approval}
		s, err = expense.NewSubmission(actor, expected, draft, now)
		changed = true
	} else {
		changed, send, err = advanceMock(&s, expense.MockSubmitted, actor, req.Action, ref, expected, row, now)
	}
	if err != nil {
		return false, nil, err
	}
	if changed {
		err = saveMockMeta(row, &s.Meta)
	}
	v.Status, v.Ref, v.DisplayName = s.Meta.Status, &s.Meta.Ref, label
	v.Amount, v.Approval = &s.Snapshot.Amount, s.Snapshot.Approval
	if s.Meta.Receipt != nil {
		v.Number = s.Meta.Receipt.Number
	}
	return changed, send, err
}
