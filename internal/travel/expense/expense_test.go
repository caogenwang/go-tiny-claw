package expense

import (
	"encoding/json"
	"errors"
	"testing"

	travelrun "github.com/caogenwang/go-tiny-claw/internal/travel/run"
)

func TestValidateEvidenceAndRules(t *testing.T) {
	for _, tc := range []struct {
		name, kind, reason string
		mutate             func(*Materials, *Rules, *Candidate)
	}{
		{"verified", Draft, "evidence_and_rules_checked", nil},
		{"amount mismatch", NeedsReview, "amount_evidence_mismatch", func(_ *Materials, _ *Rules, c *Candidate) { c.Amount.Fen++ }},
		{"currency mismatch", NeedsReview, "amount_evidence_mismatch", func(_ *Materials, _ *Rules, c *Candidate) { c.Amount.Currency = "USD" }},
		{"same value on wrong line", NeedsReview, "amount_evidence_mismatch", func(_ *Materials, _ *Rules, c *Candidate) { c.Amount.Evidence.Line = 1 }},
		{"unrelated material ref", NeedsReview, "amount_evidence_mismatch", func(_ *Materials, _ *Rules, c *Candidate) { c.Amount.Evidence.Ref = "other-invoice" }},
		{"missing evidence", NeedsReview, "amount_evidence_mismatch", func(_ *Materials, _ *Rules, c *Candidate) { c.Amount = nil }},
		{"case mismatch", NeedsReview, "scope_mismatch", func(_ *Materials, _ *Rules, c *Candidate) { c.CaseID = "other" }},
		{"candidate material version mismatch", NeedsReview, "scope_mismatch", func(_ *Materials, _ *Rules, c *Candidate) { c.MaterialVersion = "old" }},
		{"candidate rule version mismatch", NeedsReview, "scope_mismatch", func(_ *Materials, _ *Rules, c *Candidate) { c.RuleVersion = "old" }},
		{"material case mismatch", "", "", func(m *Materials, _ *Rules, _ *Candidate) { m.CaseID = "other" }},
		{"receipt material version mismatch", "", "", func(m *Materials, _ *Rules, _ *Candidate) { m.MaterialVersion = "old" }},
		{"receipt rule version mismatch", "", "", func(_ *Materials, r *Rules, _ *Candidate) { r.Version = "old" }},
		{"approval mismatch", NeedsReview, "approval_evidence_mismatch", func(_ *Materials, _ *Rules, c *Candidate) { c.Approval.Number = "TR-1180" }},
		{"approval evidence wrong line", NeedsReview, "approval_evidence_mismatch", func(_ *Materials, _ *Rules, c *Candidate) { c.Approval.Evidence.Line = 1 }},
		{"ambiguous approval", NeedsReview, "approval_unverifiable", func(m *Materials, _ *Rules, _ *Candidate) { m.Documents[1].Lines[1] = "出差审批号：TR-11B9" }},
		{"confirmed missing", NeedsMaterials, "approval_missing", func(m *Materials, _ *Rules, _ *Candidate) {
			m.ApprovalInventory, m.Documents = "missing", m.Documents[:1]
		}},
		{"unknown is not missing", NeedsReview, "approval_unverifiable", func(m *Materials, _ *Rules, _ *Candidate) {
			m.ApprovalInventory, m.Documents = "unknown", m.Documents[:1]
		}},
		{"conflicting inventory", NeedsReview, "approval_inventory_conflict", func(m *Materials, _ *Rules, _ *Candidate) { m.ApprovalInventory = "missing" }},
		{"unlabeled amount", NeedsReview, "amount_unverifiable", func(m *Materials, _ *Rules, _ *Candidate) { m.Documents[0].Lines[1] = "未税金额：CNY 31.07" }},
		{"conflicting totals", NeedsReview, "amount_unverifiable", func(m *Materials, _ *Rules, _ *Candidate) {
			m.Documents[0].Lines = append(m.Documents[0].Lines, "价税合计：CNY 31.?7")
		}},
		{"above limit", NeedsReview, "rule_not_satisfied", func(_ *Materials, r *Rules, _ *Candidate) { r.LimitFen = 3106 }},
		{"unsupported currency", NeedsReview, "rule_not_satisfied", func(m *Materials, _ *Rules, c *Candidate) {
			m.Documents[0].Lines[1], c.Amount.Currency = "价税合计：USD 31.07", "USD"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope, m, r, c := testEvidence()
			if tc.mutate != nil {
				tc.mutate(&m, &r, &c)
			}
			got, err := Validate(resultOf(t, m, r, c), scope)
			if tc.kind == "" {
				if !errors.Is(err, ErrUnavailable) || got.Kind != "" {
					t.Fatalf("outcome=%+v err=%v", got, err)
				}
				return
			}
			if err != nil || got.Kind != tc.kind || got.Reason != tc.reason || got.Scope != scope {
				t.Fatalf("outcome=%+v err=%v", got, err)
			}
			if tc.kind == Draft {
				if got.Amount == nil || *got.Amount != (AmountFinding{Fen: 3107, Currency: "CNY", Evidence: Evidence{Ref: "receipt", Line: 2}}) ||
					got.Approval == nil || *got.Approval != (ApprovalFinding{Number: "TR-1189", Evidence: Evidence{Ref: "approval", Line: 2}}) {
					t.Fatalf("draft fields=%+v amount=%+v approval=%+v", got, got.Amount, got.Approval)
				}
			} else if got.Amount != nil || got.Approval != nil {
				t.Fatalf("unverified fields escaped: %+v", got)
			}
		})
	}
}

func TestValidateRequiresBoundCompleteReceipts(t *testing.T) {
	scope, m, r, c := testEvidence()
	for _, tc := range []struct {
		name  string
		alter func(*travelrun.Result)
	}{
		{"receipt missing", func(result *travelrun.Result) { result.Receipts = result.Receipts[:1] }},
		{"scope supplied as argument", func(result *travelrun.Result) { result.Receipts[0].Arguments = json.RawMessage(`{"case_id":"other"}`) }},
		{"truncated JSON", func(result *travelrun.Result) { result.Receipts[0].Output = `{"documents":[` }},
		{"inconsistent snapshot", func(result *travelrun.Result) {
			r.LimitFen++
			result.Receipts = append(result.Receipts, receiptOf(t, RulesTool, r))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := resultOf(t, m, r, c)
			tc.alter(&result)
			if got, err := Validate(result, scope); got.Kind != "" || !errors.Is(err, ErrUnavailable) {
				t.Fatalf("outcome=%+v err=%v", got, err)
			}
		})
	}
}

func testEvidence() (Scope, Materials, Rules, Candidate) {
	scope := Scope{CaseID: "test-case", MaterialVersion: "m2", RuleVersion: "r2"}
	m := Materials{Scope: scope, ApprovalInventory: "present", Documents: []Document{
		{Ref: "receipt", Lines: []string{"备忘：CNY 31.07", "价税合计：CNY 31.07"}},
		{Ref: "approval", Lines: []string{"申请回执", "出差审批号：TR-1189"}},
	}}
	r := Rules{Version: "r2", Currency: "CNY", LimitFen: 3107, RequiresApproval: true}
	c := Candidate{Kind: "extract", Scope: scope,
		Amount:   &AmountFinding{Fen: 3107, Currency: "CNY", Evidence: Evidence{Ref: "receipt", Line: 2}},
		Approval: &ApprovalFinding{Number: "TR-1189", Evidence: Evidence{Ref: "approval", Line: 2}},
	}
	return scope, m, r, c
}

func resultOf(t *testing.T, m Materials, r Rules, c Candidate) travelrun.Result {
	t.Helper()
	return travelrun.Result{Candidate: jsonOf(t, c), Receipts: []travelrun.Receipt{receiptOf(t, MaterialsTool, m), receiptOf(t, RulesTool, r)}}
}

func receiptOf(t *testing.T, name string, v any) travelrun.Receipt {
	t.Helper()
	return travelrun.Receipt{Name: name, Arguments: json.RawMessage(`{}`), Output: jsonOf(t, v)}
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	body, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}
