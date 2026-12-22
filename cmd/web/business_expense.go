package main

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/executor"
	platformrun "github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/travel/expense"
	"github.com/caogenwang/go-tiny-claw/internal/travel/expensefixture"
	travelrun "github.com/caogenwang/go-tiny-claw/internal/travel/run"
)

const (
	expenseCapability  = "expense"
	expenseVersion     = 1
	expenseChildPrompt = "核对宿主绑定的报销单及规则，只提取有原文证据的字段。"
	expenseDraft       = `{"awaiting":"selection_ref"}`
)

type grantReader interface {
	BusinessGrantCurrent(context.Context, auth.Principal, storage.BusinessGrant) (bool, error)
}

// The catalog contains only synthetic content. It is never an access list.
func expenseFixture(g storage.BusinessGrant) (expensefixture.Source, string, bool) {
	if g.Capability != expenseCapability || g.GrantVersion <= 0 || g.ResourceVersion != "mock-materials-v1" || g.PolicyVersion != "mock-rules-v1" {
		return expensefixture.Source{}, "", false
	}
	var scenario, label string
	switch g.ResourceKey {
	case "EXP-1001":
		scenario, label = "draft", "差旅报销单 A"
	case "EXP-1002":
		scenario, label = "missing", "差旅报销单 B"
	case "EXP-1003":
		scenario, label = "ambiguous", "差旅报销单 C"
	default:
		return expensefixture.Source{}, "", false
	}
	return expensefixture.Source{Scope: expense.Scope{CaseID: g.ResourceKey, MaterialVersion: g.ResourceVersion, RuleVersion: g.PolicyVersion}, Scenario: scenario}, label, true
}

type authorizedExpenseSource struct {
	grants grantReader
	owner  auth.Principal
	grant  storage.BusinessGrant
	source expensefixture.Source
}

func (s authorizedExpenseSource) current(ctx context.Context) bool {
	if ctx.Err() != nil || s.grants == nil {
		return false
	}
	ok, err := s.grants.BusinessGrantCurrent(ctx, s.owner, s.grant)
	return err == nil && ok && ctx.Err() == nil
}

func (s authorizedExpenseSource) ReadMaterials(ctx context.Context, scope expense.Scope) (expense.Materials, error) {
	if !s.current(ctx) {
		return expense.Materials{}, expense.ErrUnavailable
	}
	return s.source.ReadMaterials(ctx, scope)
}
func (s authorizedExpenseSource) ReadRules(ctx context.Context, version string) (expense.Rules, error) {
	if !s.current(ctx) {
		return expense.Rules{}, expense.ErrUnavailable
	}
	return s.source.ReadRules(ctx, version)
}

func expenseRegistration(grants grantReader) executor.BusinessRegistration {
	return executor.BusinessRegistration{
		Capability:        executor.Capability{Name: expenseCapability, Version: expenseVersion},
		RequiresSelection: true,
		ToolNames:         []string{expense.MaterialsTool, expense.RulesTool},
		Factory: func(ctx context.Context, p auth.Principal, binding json.RawMessage) (business.Business, error) {
			var g storage.BusinessGrant
			if travelrun.DecodeObject(string(binding), &g) != nil || !g.MatchesBinding(binding) {
				return business.Business{}, expense.ErrUnavailable
			}
			fixture, _, ok := expenseFixture(g)
			s := authorizedExpenseSource{grants, p, g, fixture}
			if !ok || !s.current(ctx) {
				return business.Business{}, expense.ErrUnavailable
			}
			return expense.Business(fixture.Scope, s, s), nil
		},
	}
}

var expenseRequest = regexp.MustCompile(`^(?:请)?(?:帮我)?(?:预审|核对|检查)(?:一下)?(?:这张|选中的|已选的)?(?:差旅)?报销单[。！!]?$`)

func webTravelMockRoute(prompt string) string {
	if expenseRequest.MatchString(strings.TrimSpace(prompt)) {
		return `{"kind":"expense"}`
	}
	return webHotelInputFromText(prompt)
}

func resolveExpenseRoute(b *storage.BusinessClaim, answer string) *storage.BusinessCandidate {
	fields := webHotelObject([]byte(answer), "kind")
	var kind string
	if len(fields) != 1 || json.Unmarshal(fields["kind"], &kind) != nil || kind != expenseCapability {
		return nil
	}
	if len(b.Draft) > 0 && string(b.Draft) != expenseDraft {
		return nil
	}
	c := &storage.BusinessCandidate{Capability: expenseCapability, CapabilityVersion: expenseVersion}
	if !b.SelectionRequested {
		if b.Grant != (storage.BusinessGrant{}) || (len(b.Draft) == 0 && (b.Capability != "" || b.CapabilityVersion != 0)) {
			return nil
		}
		if len(b.Draft) > 0 && (b.Capability != expenseCapability || b.CapabilityVersion != expenseVersion) {
			return nil
		}
		c.Kind, c.Draft, c.Data = "needs_input", json.RawMessage(expenseDraft), json.RawMessage(`{"missing":["selection_ref"]}`)
		return c
	}
	if _, _, ok := expenseFixture(b.Grant); !ok || b.Capability != expenseCapability || b.CapabilityVersion != expenseVersion {
		return nil
	}
	c.Kind, c.ChildPrompt = "routed", expenseChildPrompt
	c.Binding = b.Grant.Binding()
	return c
}

type expenseProjection struct {
	Mock     bool                     `json:"mock"`
	Outcome  string                   `json:"outcome"`
	Reason   string                   `json:"reason"`
	Amount   *expense.AmountFinding   `json:"amount,omitempty"`
	Approval *expense.ApprovalFinding `json:"approval,omitempty"`
	Missing  []string                 `json:"missing,omitempty"`
}

func projectExpenseResult(b *storage.BusinessClaim, r travelrun.Result) *storage.BusinessCandidate {
	if b.Stage != platformrun.BusinessReadOnly || !b.SelectionRequested || b.Capability != expenseCapability || b.CapabilityVersion != expenseVersion || len(b.Draft) != 0 || !b.Grant.MatchesBinding(b.Binding) || len(r.Receipts) != 2 {
		return nil
	}
	fixture, _, ok := expenseFixture(b.Grant)
	if !ok {
		return nil
	}
	out, err := expense.Validate(r, fixture.Scope)
	if err != nil {
		return nil
	}
	dto := expenseProjection{Mock: true, Outcome: out.Kind, Reason: out.Reason}
	var preparation json.RawMessage
	switch out.Kind {
	case expense.Draft:
		if out.Amount == nil || out.Approval == nil {
			return nil
		}
		dto.Amount, dto.Approval = out.Amount, out.Approval
		preparation, err = json.Marshal(expense.SubmissionSnapshot{Scope: out.Scope, Amount: *out.Amount, Approval: out.Approval})
		if err != nil {
			return nil
		}
	case expense.NeedsMaterials:
		dto.Missing = out.Missing
	case expense.NeedsReview:
	default:
		return nil
	}
	data, _ := json.Marshal(dto)
	return &storage.BusinessCandidate{Capability: expenseCapability, CapabilityVersion: expenseVersion, Kind: "expense_precheck", Data: data, Preparation: preparation}
}

func webExpenseMockRead(msgs []schema.Message) schema.Message {
	const materialID = "mock-materials-read"
	const ruleID = "mock-rules-read"
	msg := schema.Message{Role: schema.RoleAssistant, Content: `{"kind":"unavailable"}`}
	var m expense.Materials
	var rules expense.Rules
	seen := false
	for i := len(msgs) - 1; i >= 0; i-- {
		v := msgs[i]
		if v.Role != schema.RoleUser {
			continue
		}
		switch v.ToolCallID {
		case materialID:
			seen = true
			if travelrun.DecodeObject(v.Content, &m) != nil {
				return msg
			}
		case ruleID:
			seen = true
			if travelrun.DecodeObject(v.Content, &rules) != nil {
				return msg
			}
		case "":
			if v.Content != expenseChildPrompt {
				return msg
			}
			if !seen {
				msg.Content = ""
				msg.ToolCalls = []schema.ToolCall{{ID: materialID, Name: expense.MaterialsTool, Arguments: json.RawMessage(`{}`)}, {ID: ruleID, Name: expense.RulesTool, Arguments: json.RawMessage(`{}`)}}
				return msg
			}
			if m.CaseID == "" || rules.Version == "" || m.RuleVersion != rules.Version {
				return msg
			}
			candidate := expense.Candidate{Kind: "extract", Scope: m.Scope}
			candidate.Amount, candidate.Approval = expensefixture.ExtractFields(m.Documents)
			raw, _ := json.Marshal(candidate)
			msg.Content = string(raw)
			return msg
		}
	}
	return msg
}
