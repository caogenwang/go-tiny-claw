package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/provider"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/travel/expense"
	"github.com/caogenwang/go-tiny-claw/internal/travel/hotel"
	travelrun "github.com/caogenwang/go-tiny-claw/internal/travel/run"
)

func TestLocalActionBoundary(t *testing.T) {
	defs := []schema.ToolDefinition{{Name: expense.MaterialsTool}, {Name: expense.RulesTool}}
	for _, tc := range []struct {
		raw   string
		count int
	}{
		{`{"tools":["get_expense_materials","unknown"]}`, 2},
		{`{"tools":["get_expense_rules","get_expense_rules"]}`, 2},
		{`{"tools":["get_expense_rules","get_expense_materials"]}`, 1},
		{`{"tools":["get_expense_rules","get_expense_materials"],"case_id":"other"}`, 2},
	} {
		m := &schema.Message{Content: tc.raw}
		if decodeLocalAction("expense", m, defs[:tc.count], "") == nil || len(m.ToolCalls) != 0 {
			t.Fatal("accepted invalid action")
		}
	}
	m := &schema.Message{Content: `{"tools":["get_expense_rules","get_expense_materials"]}`}
	if decodeLocalAction("expense", m, defs, "") != nil || len(m.ToolCalls) != 2 || m.ToolCalls[0].ID == m.ToolCalls[1].ID || string(m.ToolCalls[0].Arguments) != "{}" || string(m.ToolCalls[1].Arguments) != "{}" {
		t.Fatal("missing paired read actions")
	}
	m = &schema.Message{Content: `{"city":"北京","area":"","check_in":"2027-01-12","check_out":"2027-01-13","guests":0,"nightly_budget_fen":40000,"free_cancel":false}`}
	if decodeLocalAction("hotel", m, []schema.ToolDefinition{{Name: hotel.SearchTool}}, clarifyPrompt) != nil || len(m.ToolCalls) != 0 || m.Content != `{"kind":"clarify","missing":["guests"]}` {
		t.Fatal("missing clarification")
	}
}

// Log only protocol metadata and equality checks, never the raw responses.
type localTrace struct {
	provider.LLMProvider
	t     *testing.T
	calls []string
}

func (p *localTrace) Generate(ctx context.Context, msgs []schema.Message, defs []schema.ToolDefinition) (*schema.Message, error) {
	start := time.Now()
	m, err := p.LLMProvider.Generate(ctx, msgs, defs)
	if err != nil {
		p.t.Logf("provider error after %s", time.Since(start))
		return m, err
	}
	text := strings.TrimSpace(m.Content)
	var roles []string
	for _, msg := range msgs {
		role := string(msg.Role)
		if msg.ToolCallID != "" {
			role = "tool"
		}
		roles = append(roles, fmt.Sprintf("%s:%d", role, len(msg.Content)))
	}
	p.t.Logf("messages=%s tools=%d", strings.Join(roles, ","), len(defs))
	p.t.Logf("elapsed=%s stop=%s calls=%d bytes=%d json=%t fence=%t tool_tag=%t", time.Since(start), m.Stop, len(m.ToolCalls), len(text), json.Valid([]byte(text)), strings.Contains(text, "```"), strings.Contains(text, "<tool_call>"))
	for _, call := range m.ToolCalls {
		name := "unknown"
		for _, d := range defs {
			if d.Name == call.Name {
				name = d.Name
			}
		}
		p.calls = append(p.calls, name)
		p.t.Logf("tool=%s args_json=%t", name, json.Valid(call.Arguments))
	}
	return m, nil
}

func TestLocalTravelModel(t *testing.T) {
	model := os.Getenv("CLAW_TRAVEL_LOCAL_MODEL")
	if model == "" {
		t.Skip("set CLAW_TRAVEL_LOCAL_MODEL for local LM Studio acceptance")
	}
	for _, tc := range []struct{ name, prompt, scenario, want string }{
		{"hotel", demoPrompt, "recommend", "recommend"},
		{"colloquial", "我俩想在北京国贸附近住两晚，2027年1月12日入住，14日退房，每晚别超过六百元，得能免费取消。", "recommend", "recommend"},
		{"clarify", clarifyPrompt, "clarify", "clarify"},
		{"expense", expensePrompt, "draft", expense.Draft},
		{"evidence", "请核对这张差旅报销单的含税金额、出差审批编号，标明原文出处。", "draft", expense.Draft},
		{"missing", expensePrompt, "missing", expense.NeedsMaterials},
		{"ambiguous", expensePrompt, "ambiguous", expense.NeedsReview},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flow := "expense"
			if tc.scenario == "recommend" || tc.scenario == "clarify" {
				flow = "hotel"
			}
			p := &localTrace{LLMProvider: newLocalTravelModel(model, flow), t: t}
			if tc.scenario == "recommend" || tc.scenario == "clarify" {
				now := time.Date(2027, 1, 5, 9, 0, 0, 0, time.FixedZone("UTC+08:00", 8*3600))
				b := hotel.Business(mockHotelSource{scenario: tc.scenario, now: now}, func() time.Time { return now })
				r, err := travelrun.Execute(t.Context(), b, p, model, tc.prompt, "kind")
				if err != nil {
					t.Fatal(err)
				}
				o, err := hotel.Validate(r, now)
				if err != nil || o.Kind != tc.want {
					t.Fatalf("outcome=%s err=%v", o.Kind, err)
				}
				if tc.want == "clarify" {
					if len(p.calls) != 0 || !slices.Equal(o.Missing, []string{"guests"}) {
						t.Fatal("expected guests clarification without tools")
					}
				} else if !slices.Equal(p.calls, []string{hotel.SearchTool}) || o.Offer == nil || o.Query == nil || *o.Query != (hotel.SearchQuery{City: "北京", Area: "国贸", CheckIn: "2027-01-12", CheckOut: "2027-01-14", Guests: 2, NightlyBudgetFen: 60000, FreeCancel: true}) {
					t.Fatal("wrong query or offer")
				}
				return
			}
			scope := expense.Scope{CaseID: "EXP-1001", MaterialVersion: "mock-materials-v1", RuleVersion: "mock-rules-v1"}
			s := mockExpenseSource{scope: scope, scenario: tc.scenario}
			r, err := travelrun.Execute(t.Context(), expense.Business(scope, s, s), p, model, tc.prompt, "kind", "case_id", "material_version", "rule_version")
			if err != nil {
				t.Fatal(err)
			}
			o, err := expense.Validate(r, scope)
			var c expense.Candidate
			if travelrun.DecodeObject(r.Candidate, &c) == nil && c.Amount != nil {
				t.Logf("amount matches: fen=%t currency=%t ref=%t line=%t", c.Amount.Fen == 128560, c.Amount.Currency == "CNY", c.Amount.Evidence.Ref == "mock-invoice-1", c.Amount.Evidence.Line == 4)
			}
			slices.Sort(p.calls)
			if err != nil || !slices.Equal(p.calls, []string{expense.MaterialsTool, expense.RulesTool}) || o.Kind != tc.want || tc.want == expense.NeedsReview && o.Reason != "amount_unverifiable" {
				t.Fatalf("outcome=%s reason=%s err=%v", o.Kind, o.Reason, err)
			}
			if o.Kind == expense.Draft && (o.Amount == nil || o.Amount.Fen != 128560 || o.Amount.Evidence.Line != 4 || o.Approval == nil || o.Approval.Number != "TR-4107" || o.Approval.Evidence.Line != 2) {
				t.Fatal("wrong findings")
			}
		})
	}
}
