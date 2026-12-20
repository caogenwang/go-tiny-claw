package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/travel/expense"
	"github.com/caogenwang/go-tiny-claw/internal/travel/hotel"
	travelrun "github.com/caogenwang/go-tiny-claw/internal/travel/run"
)

func TestExpenseCLIScenarios(t *testing.T) {
	for _, tc := range []struct {
		scenario, kind, reason string
		wantErr                error
	}{
		{"draft", expense.Draft, "evidence_and_rules_checked", nil},
		{"missing", expense.NeedsMaterials, "approval_missing", nil},
		{"ambiguous", expense.NeedsReview, "amount_unverifiable", nil},
		{"materials-unavailable", "", "", expense.ErrUnavailable},
		{"rules-unavailable", "", "", expense.ErrUnavailable},
		{"model-error", "", "", errScriptedModel},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := execute(t.Context(), []string{"-flow", "expense", "-scenario", tc.scenario}, &stdout, &stderr)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) || stdout.Len() != 0 {
					t.Fatalf("stdout=%q err=%v", stdout.String(), err)
				}
				return
			}
			var got struct {
				Mock bool `json:"mock"`
				expense.Outcome
			}
			if err != nil || json.Unmarshal(stdout.Bytes(), &got) != nil || !got.Mock || got.Kind != tc.kind || got.Reason != tc.reason || got.CaseID != "EXP-1001" {
				t.Fatalf("stdout=%q stderr=%q err=%v", stdout.String(), stderr.String(), err)
			}
			switch got.Kind {
			case expense.Draft:
				wantAmount := expense.AmountFinding{Fen: 128560, Currency: "CNY", Evidence: expense.Evidence{Ref: "mock-invoice-1", Line: 4}}
				wantApproval := expense.ApprovalFinding{Number: "TR-4107", Evidence: expense.Evidence{Ref: "mock-trip-1", Line: 2}}
				if got.Amount == nil || *got.Amount != wantAmount || got.Approval == nil || *got.Approval != wantApproval {
					t.Fatalf("unexpected draft: %s", stdout.String())
				}
			case expense.NeedsMaterials:
				if !slices.Equal(got.Missing, []string{"approval_number"}) || got.Amount != nil || got.Approval != nil {
					t.Fatalf("expected only missing field: %s", stdout.String())
				}
			case expense.NeedsReview:
				if len(got.Missing) != 0 || got.Amount != nil || got.Approval != nil {
					t.Fatalf("unverified fields escaped: %s", stdout.String())
				}
			}
		})
	}
}

type readMaterialsFunc func(context.Context, expense.Scope) (expense.Materials, error)

func (f readMaterialsFunc) ReadMaterials(ctx context.Context, scope expense.Scope) (expense.Materials, error) {
	return f(ctx, scope)
}

type readRulesFunc func(context.Context, string) (expense.Rules, error)

func (f readRulesFunc) ReadRules(ctx context.Context, version string) (expense.Rules, error) {
	return f(ctx, version)
}

func TestExpenseConcurrentCallsMatchReceiptsByID(t *testing.T) {
	scope := expense.Scope{CaseID: "case-test", MaterialVersion: "m2", RuleVersion: "r3"}
	source := mockExpenseSource{scope: scope, scenario: "draft"}
	materialStarted, ruleStarted := make(chan struct{}, 1), make(chan struct{}, 1)
	material := readMaterialsFunc(func(ctx context.Context, got expense.Scope) (expense.Materials, error) {
		materialStarted <- struct{}{}
		select {
		case <-ruleStarted:
			return source.ReadMaterials(ctx, got)
		case <-ctx.Done():
			return expense.Materials{}, ctx.Err()
		}
	})
	rules := readRulesFunc(func(ctx context.Context, version string) (expense.Rules, error) {
		ruleStarted <- struct{}{}
		select {
		case <-materialStarted:
			return source.ReadRules(ctx, version)
		case <-ctx.Done():
			return expense.Rules{}, ctx.Err()
		}
	})
	script := expenseScript{scope: scope}
	checkedOrder := false
	p := scriptFunc(func(ctx context.Context, messages []schema.Message, defs []schema.ToolDefinition) (*schema.Message, error) {
		midx, ridx := -1, -1
		for i, m := range messages {
			switch m.ToolCallID {
			case materialsCall:
				midx = i
			case rulesCall:
				ridx = i
			}
		}
		if midx >= 0 && ridx >= 0 {
			// Exercise both delivery orders without depending on scheduling.
			asDelivered, err := script.Generate(ctx, messages, defs)
			if err != nil {
				return nil, err
			}
			swapped := slices.Clone(messages)
			swapped[midx], swapped[ridx] = swapped[ridx], swapped[midx]
			out, err := script.Generate(ctx, swapped, defs)
			if err != nil {
				return nil, err
			}
			if out.Content != asDelivered.Content {
				return nil, errors.New("tool result order changed candidate")
			}
			checkedOrder = true
			return out, nil
		}
		return script.Generate(ctx, messages, defs)
	})
	res, err := travelrun.Execute(t.Context(), expense.Business(scope, material, rules), p, "scripted", expensePrompt, "kind")
	if err != nil || len(res.Receipts) != 2 || !checkedOrder {
		t.Fatalf("receipts=%d checkedOrder=%t err=%v", len(res.Receipts), checkedOrder, err)
	}
	got, err := expense.Validate(res, scope)
	if err != nil || got.Kind != expense.Draft || got.Scope != scope {
		t.Fatalf("outcome=%+v err=%v", got, err)
	}
}

func TestExpenseToolScopeAndIsolation(t *testing.T) {
	scope := expense.Scope{CaseID: "test", MaterialVersion: "m", RuleVersion: "r"}
	materials := readMaterialsFunc(func(context.Context, expense.Scope) (expense.Materials, error) {
		t.Error("unapproved call reached material source")
		return expense.Materials{}, expense.ErrUnavailable
	})
	rules := readRulesFunc(func(context.Context, string) (expense.Rules, error) {
		t.Error("unapproved call reached rules source")
		return expense.Rules{}, expense.ErrUnavailable
	})
	b := expense.Business(scope, materials, rules)
	if b.EnableSubagent {
		t.Fatal("subagent must be disabled")
	}
	for _, tool := range b.Tools(t.TempDir()) {
		if tool.Spec().SideEffect || tool.Meta().SideEffect != schema.SideEffectRead {
			t.Errorf("wrong side effect for %s", tool.Name())
		}
		for _, c := range []policy.Call{
			{Tool: tool.Name(), Known: false},
			{Tool: tool.Name(), Known: true, SideEffect: true},
			{Tool: hotel.SearchTool, Known: true},
		} {
			if b.Policy(t.Context(), c).Decision != policy.Deny {
				t.Errorf("policy did not deny %+v", c)
			}
		}
	}
	first := true
	p := scriptFunc(func(ctx context.Context, messages []schema.Message, defs []schema.ToolDefinition) (*schema.Message, error) {
		if len(defs) != 2 || !slices.ContainsFunc(defs, func(d schema.ToolDefinition) bool { return d.Name == expense.MaterialsTool }) ||
			!slices.ContainsFunc(defs, func(d schema.ToolDefinition) bool { return d.Name == expense.RulesTool }) {
			return nil, errors.New("unexpected tool catalog")
		}
		if first {
			first = false
			return &schema.Message{Role: schema.RoleAssistant, ToolCalls: []schema.ToolCall{
				{ID: "foreign-hotel", Name: hotel.SearchTool, Arguments: json.RawMessage(`{}`)},
				{ID: "foreign-bash", Name: "bash", Arguments: json.RawMessage(`{}`)},
				{ID: "arbitrary-case", Name: expense.MaterialsTool, Arguments: json.RawMessage(`{"case_id":"other"}`)},
				{ID: "arbitrary-rules", Name: expense.RulesTool, Arguments: json.RawMessage(`{"version":"old"}`)},
			}}, nil
		}
		return &schema.Message{Role: schema.RoleAssistant, Content: `{"kind":"extract"}`}, nil
	})
	res, err := travelrun.Execute(t.Context(), b, p, "scripted", expensePrompt, "kind")
	if err != nil || len(res.Receipts) != 0 {
		t.Fatalf("receipts=%+v err=%v", res.Receipts, err)
	}
	if got, err := expense.Validate(res, scope); got.Kind != "" || !errors.Is(err, expense.ErrUnavailable) {
		t.Fatalf("outcome=%+v err=%v", got, err)
	}
}
