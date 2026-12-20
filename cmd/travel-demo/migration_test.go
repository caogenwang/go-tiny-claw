package main

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/travel/expense"
	"github.com/caogenwang/go-tiny-claw/internal/travel/hotel"
	travelrun "github.com/caogenwang/go-tiny-claw/internal/travel/run"
)

func TestTravelMigrationHotelPort(t *testing.T) {
	q, now := fixture()
	clock := func() time.Time { return now }
	baseline, baselineDefs := migrateHotel(t, mockHotelSource{scenario: "recommend", now: now}, q, clock)

	// An independent in-memory catalog, not a wrapper around mockHotelSource.
	alternative := hotelSourceFunc(func(_ context.Context, query hotel.SearchQuery) (hotel.SearchResult, error) {
		if query != q {
			return hotel.SearchResult{}, errors.New("catalog got a different search")
		}
		return hotel.SearchResult{Complete: true, Offers: []hotel.Offer{{
			ID: "catalog-twin", Hotel: "模拟目录西店", Room: "双床房", City: query.City, Area: query.Area,
			CheckIn: query.CheckIn, CheckOut: query.CheckOut, Capacity: 2,
			TotalFen: 86420, Currency: "CNY", CancelTerms: "模拟目录取消条款",
			FreeCancelUntil: now.Add(48 * time.Hour), ExpiresAt: now.Add(time.Hour),
		}}}, nil
	})
	got, gotDefs := migrateHotel(t, alternative, q, clock)
	if len(baselineDefs) != 1 || baselineDefs[0].Name != hotel.SearchTool || !reflect.DeepEqual(baselineDefs, gotDefs) {
		t.Fatalf("hotel tool contract changed: %v -> %v", baselineDefs, gotDefs)
	}
	if baseline.Kind != "recommend" || baseline.Offer == nil || baseline.Offer.ID != "mock-basic" || baseline.Offer.TotalFen != 98000 {
		t.Fatalf("wrong baseline: %+v offer=%+v", baseline, baseline.Offer)
	}
	if got.Kind != "recommend" || got.Query == nil || *got.Query != q || got.Partial || got.Offer == nil ||
		got.Offer.ID != "catalog-twin" || got.Offer.TotalFen != 86420 || got.Offer.CancelTerms != "模拟目录取消条款" {
		t.Fatalf("outcome did not follow replacement catalog: %+v offer=%+v", got, got.Offer)
	}
}

func migrateHotel(t *testing.T, source hotel.OfferSource, q hotel.SearchQuery, clock func() time.Time) (hotel.Outcome, []schema.ToolDefinition) {
	t.Helper()
	p := &hotelScript{query: q}
	capture, defs := captureMigrationTools(p.Generate)
	res, err := travelrun.Execute(t.Context(), hotel.Business(source, clock), capture, "scripted", demoPrompt, "kind")
	if err != nil || len(res.Receipts) != 1 || res.Receipts[0].Name != hotel.SearchTool {
		t.Fatalf("hotel receipts=%+v err=%v", res.Receipts, err)
	}
	out, err := hotel.Validate(res, clock())
	if err != nil {
		t.Fatal(err)
	}
	return out, *defs
}

func TestTravelMigrationExpensePorts(t *testing.T) {
	baselineScope := expense.Scope{CaseID: "migration-case", MaterialVersion: "materials-v1", RuleVersion: "rules-v1"}
	baselineSource := mockExpenseSource{scope: baselineScope, scenario: "draft"}
	baseline, baselineDefs := migrateExpense(t, baselineScope, baselineSource, baselineSource)
	if baseline.Kind != expense.Draft || baseline.Amount == nil || baseline.Amount.Fen != 128560 {
		t.Fatalf("wrong baseline: %+v amount=%+v", baseline, baseline.Amount)
	}
	if len(baselineDefs) != 2 {
		t.Fatalf("wrong expense tool count: %v", baselineDefs)
	}

	// Replace materials independently, leaving the original RuleSource in place.
	scope := baselineScope
	scope.MaterialVersion = "materials-v2"
	material := readMaterialsFunc(func(_ context.Context, got expense.Scope) (expense.Materials, error) {
		if got.CaseID != scope.CaseID || got.MaterialVersion != scope.MaterialVersion {
			return expense.Materials{}, errors.New("unknown archive snapshot")
		}
		return expense.Materials{Scope: got, ApprovalInventory: "present", Documents: []expense.Document{
			{Ref: "archive-export", Lines: []string{"价税合计：CNY 910.25", "归档摘要", "出差审批号：TR-92350"}},
		}}, nil
	})
	got, gotDefs := migrateExpense(t, scope, material, baselineSource)
	if !reflect.DeepEqual(baselineDefs, gotDefs) {
		t.Fatalf("material swap changed tool contract: %v -> %v", baselineDefs, gotDefs)
	}
	wantAmount := expense.AmountFinding{Fen: 91025, Currency: "CNY", Evidence: expense.Evidence{Ref: "archive-export", Line: 1}}
	wantApproval := expense.ApprovalFinding{Number: "TR-92350", Evidence: expense.Evidence{Ref: "archive-export", Line: 3}}
	if got.Kind != expense.Draft || got.Scope != scope || got.Amount == nil || *got.Amount != wantAmount || got.Approval == nil || *got.Approval != wantApproval {
		t.Fatalf("outcome did not follow archived OCR: %+v amount=%+v approval=%+v", got, got.Amount, got.Approval)
	}

	// Keep material data unchanged and replace only the applicable policy.
	tighter := scope
	tighter.RuleVersion = "rules-v2"
	rules := readRulesFunc(func(_ context.Context, version string) (expense.Rules, error) {
		if version != tighter.RuleVersion {
			return expense.Rules{}, errors.New("unknown policy version")
		}
		return expense.Rules{Version: version, Currency: "CNY", LimitFen: 90000, RequiresApproval: true}, nil
	})
	got, gotDefs = migrateExpense(t, tighter, material, rules)
	if !reflect.DeepEqual(baselineDefs, gotDefs) {
		t.Fatalf("rule swap changed tool contract: %v -> %v", baselineDefs, gotDefs)
	}
	if got.Kind != expense.NeedsReview || got.Reason != "rule_not_satisfied" || got.Scope != tighter || got.Amount != nil || got.Approval != nil {
		t.Fatalf("replacement policy should reject the same extraction: %+v", got)
	}
}

func migrateExpense(t *testing.T, scope expense.Scope, material expense.MaterialSource, rules expense.RuleSource) (expense.Outcome, []schema.ToolDefinition) {
	t.Helper()
	capture, defs := captureMigrationTools((expenseScript{scope: scope}).Generate)
	res, err := travelrun.Execute(t.Context(), expense.Business(scope, material, rules), capture, "scripted", expensePrompt,
		"kind", "case_id", "material_version", "rule_version")
	if err != nil || len(res.Receipts) != 2 {
		t.Fatalf("expense receipts=%+v err=%v", res.Receipts, err)
	}
	if got := map[string]bool{res.Receipts[0].Name: true, res.Receipts[1].Name: true}; !got[expense.MaterialsTool] || !got[expense.RulesTool] {
		t.Fatalf("wrong expense receipts: %+v", res.Receipts)
	}
	out, err := expense.Validate(res, scope)
	if err != nil {
		t.Fatal(err)
	}
	return out, *defs
}

// Capture the tool definitions presented to the provider before it asks for
// any tool. They include each name, description and argument schema.
func captureMigrationTools(next scriptFunc) (scriptFunc, *[]schema.ToolDefinition) {
	var first []schema.ToolDefinition
	return func(ctx context.Context, messages []schema.Message, defs []schema.ToolDefinition) (*schema.Message, error) {
		if first == nil {
			first = append([]schema.ToolDefinition{}, defs...)
		}
		return next(ctx, messages, defs)
	}, &first
}
