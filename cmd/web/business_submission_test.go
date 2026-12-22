package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/travel/expense"
	wr "github.com/caogenwang/go-tiny-claw/internal/travel/workflowrecord"
)

func submissionFixture(t *testing.T) storage.MockWorkflow {
	t.Helper()
	g := expenseTestGrant("EXP-1001")
	amount := expense.AmountFinding{Fen: 128560, Currency: "CNY", Evidence: expense.Evidence{Ref: "mock-invoice-1", Line: 4}}
	approval := &expense.ApprovalFinding{Number: "TR-4107", Evidence: expense.Evidence{Ref: "mock-trip-1", Line: 2}}
	payload, err := json.Marshal(expense.SubmissionSnapshot{Scope: expense.Scope{CaseID: g.ResourceKey, MaterialVersion: g.ResourceVersion, RuleVersion: g.PolicyVersion}, Amount: amount, Approval: approval})
	if err != nil {
		t.Fatal(err)
	}
	public, err := json.Marshal(expenseProjection{Mock: true, Outcome: expense.Draft, Reason: "evidence_and_rules_checked", Amount: &amount, Approval: approval})
	if err != nil {
		t.Fatal(err)
	}
	return storage.MockWorkflow{Grant: g, Payload: payload, Source: &storage.BusinessResult{Data: public}}
}

func TestExpenseSubmissionFrozenDraft(t *testing.T) {
	for name, change := range map[string]func(*storage.MockWorkflow){
		"missing":   func(w *storage.MockWorkflow) { w.Grant.ResourceKey = "EXP-1002" },
		"ambiguous": func(w *storage.MockWorkflow) { w.Grant.ResourceKey = "EXP-1003" },
		"materials": func(w *storage.MockWorkflow) { w.Grant.ResourceVersion = "mock-materials-v2" },
		"rules":     func(w *storage.MockWorkflow) { w.Grant.PolicyVersion = "mock-rules-v2" },
		"grant":     func(w *storage.MockWorkflow) { w.Grant.GrantVersion = 0 },
		"legacy":    func(w *storage.MockWorkflow) { w.Payload = nil },
		"public": func(w *storage.MockWorkflow) {
			w.Source.Data = bytes.ReplaceAll(w.Source.Data, []byte("128560"), []byte("128561"))
		},
		"both": func(w *storage.MockWorkflow) {
			w.Source.Data = bytes.ReplaceAll(w.Source.Data, []byte("128560"), []byte("128561"))
			w.Payload = bytes.ReplaceAll(w.Payload, []byte("128560"), []byte("128561"))
		},
		"approval": func(w *storage.MockWorkflow) {
			w.Payload = bytes.ReplaceAll(w.Payload, []byte("TR-4107"), []byte("TR-4108"))
		},
		"currency": func(w *storage.MockWorkflow) { w.Payload = bytes.ReplaceAll(w.Payload, []byte("CNY"), []byte("USD")) },
		"line": func(w *storage.MockWorkflow) {
			w.Payload = bytes.ReplaceAll(w.Payload, []byte(`"line":4`), []byte(`"line":3`))
		},
	} {
		t.Run(name, func(t *testing.T) {
			row := submissionFixture(t)
			change(&row)
			if _, _, err := checkedExpenseDraft(t.Context(), &row); err == nil {
				t.Fatal("accepted inconsistent draft")
			}
		})
	}
}

type submissionHTTPFixture struct {
	row   storage.MockWorkflow
	sends []json.RawMessage
	calls int
}

func (f *submissionHTTPFixture) MockWorkflow(_ context.Context, _ *scheduler.Permit, req storage.MockRequest, step storage.MockTransition) error {
	f.calls++
	if req.Owner != webOwner || req.RunID != "r_fixture001" || !req.RequiresSelection || req.Capability != "expense" || req.Kind != "expense_precheck" || req.Version != 1 {
		return errors.New("wrong binding")
	}
	changed, send, err := step(&f.row)
	if changed {
		f.row.Source = nil
	}
	if len(send) > 0 {
		f.sends = append(f.sends, send)
	}
	return err
}

func TestExpenseSubmissionHTTP(t *testing.T) {
	c := runtimeConfigFixture()
	c.BusinessMock = false
	c.ExpenseSubmission = true
	if c.validate() == nil {
		t.Fatal("enabled without business Mock")
	}
	c.BusinessMock = true
	if c.validate() != nil || c.HotelBooking {
		t.Fatal("submission must not depend on booking")
	}
	p, cookie, _, do := runPlatform(t, &fixtureRuns{})
	p.business = (&businessHTTPFixture{}).service()
	const url = "/api/v1/travel/expense-submissions/r_fixture001"
	assertAPIError(t, do("GET", url, ""), 503)
	f := &submissionHTTPFixture{row: submissionFixture(t)}
	p.business.submission = f
	assertAPIError(t, do("GET", "/api/v1/travel/hotel-bookings/r_fixture001", ""), 503)
	for _, op := range []string{"prepare", "confirm", "submit", "reconcile"} {
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, platformRequest("POST", url+"/"+op, "{}", cookie, ""))
		assertAPIError(t, rec, 403)
		assertAPIError(t, do("GET", url+"/"+op, ""), 405)
	}
	assertAPIError(t, do("GET", url+"?amount=1", ""), 400)
	assertAPIError(t, do("POST", url+"/prepare", `{"fen":1}`), 400)
	if f.calls != 0 {
		t.Fatal("invalid request reached storage")
	}
	state := func(action, body, status string) submissionView {
		t.Helper()
		method := "POST"
		if action == "" {
			method = "GET"
		}
		r := do(method, url+action, body)
		var v submissionView
		if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &v) != nil || v.Status != status {
			t.Fatalf("%s: got %d %s want %s", action, r.Code, v.Status, status)
		}
		for _, field := range []string{"intent", "grant", "owner", "events", "EXP-1001", "mock-materials", "mock-rules"} {
			if strings.Contains(r.Body.String(), field) {
				t.Fatal("private field", field)
			}
		}
		return v
	}
	payload := f.row.Payload
	f.row.Payload = nil
	state("", "", "unavailable")
	assertAPIError(t, do("POST", url+"/prepare", "{}"), 409)
	f.row.Payload = payload
	state("", "", "not_prepared")
	v := state("/prepare", "{}", wr.AwaitingConfirmation)
	if v.Ref == nil || !submissionID.MatchString(v.Ref.ID) || v.Amount == nil || v.Amount.Fen != 128560 || v.Approval == nil || v.Approval.Number != "TR-4107" {
		t.Fatal("missing frozen view")
	}
	ref, _ := json.Marshal(v.Ref)
	body := string(ref)
	assertAPIError(t, do("POST", url+"/confirm", strings.TrimSuffix(body, "}")+`,"amount":{"fen":1}}`), 400)
	assertAPIError(t, do("POST", url+"/confirm", strings.Replace(body, "ex_", "bk_", 1)), 400)
	assertAPIError(t, do("POST", url+"/submit", body), 409)
	stale := *v.Ref
	stale.Version++
	old, _ := json.Marshal(stale)
	assertAPIError(t, do("POST", url+"/confirm", string(old)), 409)
	if f.row.Intent != "" {
		t.Fatal("unexpected intent")
	}
	f.row.Grant.GrantVersion++
	req := storage.MockRequest{Owner: webOwner, RunID: v.RunID, Capability: "expense", Version: 1, RequiresSelection: true, Kind: "expense_precheck", Action: "confirm"}
	var check submissionView
	if _, _, err := check.transition(t.Context(), req, *v.Ref, &f.row, time.Now()); !errors.Is(err, session.ErrCorrupt) {
		t.Fatal("grant substitution accepted", err)
	}
	f.row.Grant.GrantVersion--
	state("/confirm", body, wr.Confirmed)
	original := f.row.Intent
	state("/confirm", body, wr.Confirmed)
	state("/submit", body, wr.Unknown)
	state("/submit", body, wr.Unknown)
	state("/reconcile", body, wr.Unknown)
	if original == "" || f.row.Intent != original || len(f.sends) != 1 {
		t.Fatal("intent or delivery count changed")
	}
	f.row.Receipt = bytes.ReplaceAll(f.sends[0], []byte(original), []byte("different"))
	state("/reconcile", body, wr.Unknown)
	f.row.Receipt = f.sends[0]
	state("", "", wr.Unknown)
	done := state("/reconcile", body, expense.MockSubmitted)
	if done.Number == "" || state("/reconcile", body, expense.MockSubmitted).Number != done.Number || len(f.sends) != 1 {
		t.Fatal("receipt replay changed result")
	}
}
