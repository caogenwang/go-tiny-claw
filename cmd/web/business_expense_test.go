package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	platformrun "github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/travel/expense"
)

type expenseAccess struct {
	owner auth.Principal
	grant storage.BusinessGrant
	err   error
}

func (a *expenseAccess) BusinessGrantCurrent(_ context.Context, p auth.Principal, g storage.BusinessGrant) (bool, error) {
	return p == a.owner && g == a.grant, a.err
}

func expenseTestGrant(key string) storage.BusinessGrant {
	return storage.BusinessGrant{Capability: expenseCapability, ResourceKey: key, GrantVersion: 1, ResourceVersion: "mock-materials-v1", PolicyVersion: "mock-rules-v1"}
}

func TestWebExpenseControlledPrecheck(t *testing.T) {
	for _, tc := range []struct{ key, outcome, reason string }{
		{"EXP-1001", expense.Draft, "evidence_and_rules_checked"},
		{"EXP-1002", expense.NeedsMaterials, "approval_missing"},
		{"EXP-1003", expense.NeedsReview, "amount_unverifiable"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			parent := webHotelTestClaim(platformrun.BusinessRoute, "route", 1)
			parent.Prompt = "帮我预审选中的报销单"
			g := expenseTestGrant(tc.key)
			cfg, err := webTravelBusiness(func() time.Time { return webHotelTestAcceptedAt }, &expenseAccess{owner: parent.Owner, grant: g})
			if err != nil {
				t.Fatal(err)
			}
			run := controlledTravelRun(t, cfg)
			_, ask := run(webHotelTestDir(t), webHotelTestDir(t), parent)
			if ask == nil || ask.Kind != "needs_input" || string(ask.Data) != `{"missing":["selection_ref"]}` || len(ask.Binding) != 0 {
				t.Fatal("missing clarification", ask)
			}
			work, trace := webHotelTestDir(t), webHotelTestDir(t)
			parent.Business.Capability, parent.Business.CapabilityVersion, parent.Business.Draft = ask.Capability, ask.CapabilityVersion, ask.Draft
			parent.Business.SelectionRequested, parent.Business.Grant = true, g
			evidence, route := run(work, trace, parent)
			if route == nil || route.Kind != "routed" || !g.MatchesBinding(route.Binding) || route.ChildPrompt != expenseChildPrompt {
				t.Fatal("unbound route", route)
			}
			child := webHotelTestClaim(platformrun.BusinessReadOnly, "child", evidence.EndSeq)
			child.Prompt = route.ChildPrompt
			child.Business.Capability, child.Business.CapabilityVersion, child.Business.Binding = route.Capability, route.CapabilityVersion, route.Binding
			child.Business.SelectionRequested, child.Business.Grant = true, g
			evidence, card := run(work, trace, child)
			var data expenseProjection
			if card == nil || card.Kind != "expense_precheck" || json.Unmarshal(card.Data, &data) != nil || !data.Mock || data.Outcome != tc.outcome || data.Reason != tc.reason {
				t.Fatal("unexpected projection", card)
			}
			for _, private := range []string{tc.key, "case_id", "material_version", "rule_version", "价税合计", "128S", "documents"} {
				if strings.Contains(string(card.Data), private) {
					t.Fatal("private field in projection", private)
				}
			}
			if len(ask.Preparation)+len(route.Preparation) != 0 || (len(card.Preparation) > 0) != (tc.outcome == expense.Draft) {
				t.Fatal("unexpected preparation eligibility")
			}
			if tc.outcome == expense.Draft {
				var frozen expense.SubmissionSnapshot
				if json.Unmarshal(card.Preparation, &frozen) != nil || frozen.CaseID != tc.key || frozen.MaterialVersion != g.ResourceVersion || frozen.RuleVersion != g.PolicyVersion || frozen.Amount.Fen != 128560 || frozen.Approval == nil || frozen.Approval.Number != "TR-4107" {
					t.Fatal("missing private scope or verified evidence")
				}
				if data.Amount == nil || data.Amount.Fen != 128560 || data.Amount.Evidence.Line != 4 || data.Approval == nil || data.Approval.Number != "TR-4107" || data.Approval.Evidence.Line != 2 {
					t.Fatal("wrong findings")
				}
			} else if data.Amount != nil || data.Approval != nil || (len(data.Missing) > 0) != (tc.outcome == expense.NeedsMaterials) {
				t.Fatal("unverified fields")
			}
			count := 0
			for i, ev := range evidence.Events {
				if ev.Type != session.TypeToolResult {
					continue
				}
				count++
				var receipt session.ToolResult
				if err := ev.Decode(&receipt); err != nil {
					t.Fatal(err)
				}
				receipt.Output = `{}`
				evidence.Events[i].Data = webHotelJSON(t, receipt)
				if got, err := cfg.Verify(t.Context(), child, evidence); err != nil || got != nil {
					t.Fatal("invalid receipt published", got, err)
				}
				evidence.Events[i] = ev
			}
			if count != 2 {
				t.Fatalf("got %d receipts", count)
			}
			child.Business.Grant.GrantVersion++
			if got, err := cfg.Verify(t.Context(), child, evidence); err != nil || got != nil {
				t.Fatal("changed binding published", got, err)
			}
		})
	}
}

func TestExpenseAccessAtAssemblyAndEachRead(t *testing.T) {
	ctx := t.Context()
	g := expenseTestGrant("EXP-1001")
	access := &expenseAccess{owner: webOwner, grant: g}
	factory := expenseRegistration(access).Factory
	b, err := factory(ctx, webOwner, g.Binding())
	if err != nil {
		t.Fatal(err)
	}
	other := webOwner
	other.UserID = "different-user"
	if _, err := factory(ctx, other, g.Binding()); !errors.Is(err, expense.ErrUnavailable) {
		t.Fatal("wrong owner", err)
	}
	tools := b.Tools(t.TempDir())
	if len(tools) != 2 {
		t.Fatalf("tools=%d", len(tools))
	}
	if _, err := tools[0].Execute(ctx, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	access.grant.GrantVersion++
	for _, tool := range tools {
		if output, err := tool.Execute(ctx, json.RawMessage(`{}`)); err == nil || strings.Contains(output, "TR-4107") {
			t.Fatal("read after grant changed", tool.Name())
		}
	}
	if _, err := factory(ctx, webOwner, g.Binding()); !errors.Is(err, expense.ErrUnavailable) {
		t.Fatal("stale version", err)
	}
	access.grant, access.err = g, context.DeadlineExceeded
	if _, err := factory(ctx, webOwner, g.Binding()); !errors.Is(err, expense.ErrUnavailable) {
		t.Fatal("authorization timeout", err)
	}
	access.err = nil
	for _, field := range []string{"materials", "rules", "resource"} {
		access.grant = g
		switch field {
		case "materials":
			access.grant.ResourceVersion = "stale"
		case "rules":
			access.grant.PolicyVersion = "stale"
		case "resource":
			access.grant.ResourceKey = "unknown"
		}
		if _, err := factory(ctx, webOwner, access.grant.Binding()); !errors.Is(err, expense.ErrUnavailable) {
			t.Fatal(field, err)
		}
	}
}

func TestExpenseRouteRejectsMixedOrUntrustedSelection(t *testing.T) {
	for _, prompt := range []string{"预审报销单并送审", "审批报销单", "预审报销单并查询北京酒店", "预审报销单 EXP-1001", "付款"} {
		if got := webTravelMockRoute(prompt); got != `{"kind":"none"}` {
			t.Errorf("unexpected route %q: %s", prompt, got)
		}
	}
	b := &storage.BusinessClaim{Capability: expenseCapability, CapabilityVersion: expenseVersion, SelectionRequested: true, Grant: expenseTestGrant("EXP-1001")}
	for _, answer := range []string{`{"kind":"expense","case_id":"EXP-1002"}`, `{"kind":"expense","kind":"expense"}`, `{"kind":"expense","input":{}}`} {
		if got := resolveExpenseRoute(b, answer); got != nil {
			t.Fatal("accepted untrusted model input", answer)
		}
	}
	b.Grant = storage.BusinessGrant{}
	if got := resolveExpenseRoute(b, `{"kind":"expense"}`); got != nil {
		t.Fatal("unresolved selection routed")
	}
}
