package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"

	"github.com/caogenwang/go-tiny-claw/internal/provider"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/travel/expense"
	travelrun "github.com/caogenwang/go-tiny-claw/internal/travel/run"
)

const expensePrompt = "帮我预审这张差旅报销单，核对含税总额和出差审批号，指出还缺什么。"

var errScriptedModel = errors.New("模拟报销模型调用失败")

func executeExpense(ctx context.Context, scenario, model, prompt string, out io.Writer) error {
	if scenario == "" {
		scenario = "draft"
	}
	switch scenario {
	case "draft", "missing", "ambiguous", "materials-unavailable", "rules-unavailable":
	case "model-error":
		if model != "" {
			return errors.New("model-error 仅用于离线脚本")
		}
	default:
		return errors.New("未知报销模拟场景")
	}
	if prompt == "" {
		prompt = expensePrompt
	}
	scope := expense.Scope{CaseID: "EXP-1001", MaterialVersion: "mock-materials-v1", RuleVersion: "mock-rules-v1"}
	source := mockExpenseSource{scope: scope, scenario: scenario}
	var p provider.LLMProvider
	if model == "" {
		model = "travel-scripted"
		p = expenseScript{scope: scope, fail: scenario == "model-error"}
	} else {
		p = provider.NewOpenAICompatibleProvider("http://127.0.0.1:1234/v1", "", model)
	}
	res, err := travelrun.Execute(ctx, expense.Business(scope, source, source), p, model, prompt, "kind", "case_id", "material_version", "rule_version")
	if err != nil {
		return err
	}
	result, err := expense.Validate(res, scope)
	if err != nil {
		return err
	}
	return writeOutcome(out, struct {
		Mock bool `json:"mock"`
		expense.Outcome
	}{true, result})
}

type mockExpenseSource struct {
	scope    expense.Scope
	scenario string
}

func (s mockExpenseSource) ReadMaterials(ctx context.Context, scope expense.Scope) (expense.Materials, error) {
	if err := ctx.Err(); err != nil {
		return expense.Materials{}, err
	}
	if scope != s.scope || s.scenario == "materials-unavailable" {
		return expense.Materials{}, expense.ErrUnavailable
	}
	invoice := expense.Document{Ref: "mock-invoice-1", Lines: []string{
		"电子发票（模拟）", "不含税小计：CNY 1200.00", "税额：CNY 85.60", "价税合计：CNY 1285.60",
	}}
	if s.scenario == "ambiguous" {
		invoice.Lines[3] = "价税合计：CNY 128S.60"
	}
	m := expense.Materials{Scope: scope, ApprovalInventory: "missing", Documents: []expense.Document{invoice}}
	if s.scenario != "missing" {
		m.ApprovalInventory = "present"
		m.Documents = append(m.Documents, expense.Document{Ref: "mock-trip-1", Lines: []string{
			"差旅申请回执（模拟）", "出差审批号：TR-4107",
		}})
	}
	return m, nil
}

func (s mockExpenseSource) ReadRules(ctx context.Context, version string) (expense.Rules, error) {
	if err := ctx.Err(); err != nil {
		return expense.Rules{}, err
	}
	if version != s.scope.RuleVersion || s.scenario == "rules-unavailable" {
		return expense.Rules{}, expense.ErrUnavailable
	}
	return expense.Rules{Version: version, Currency: "CNY", LimitFen: 200_000, RequiresApproval: true}, nil
}

const (
	materialsCall = "demo-expense-materials"
	rulesCall     = "demo-expense-rules"
)

// expenseScript is a deterministic stand-in, not a general OCR parser. It
// processes the mock syntax independently of the business verifier.
type expenseScript struct {
	scope expense.Scope
	fail  bool
}

func (s expenseScript) Generate(ctx context.Context, messages []schema.Message, defs []schema.ToolDefinition) (*schema.Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.fail {
		return nil, errScriptedModel
	}
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m.Role != schema.RoleAssistant || len(m.ToolCalls) == 0 {
			continue
		}
		if !hasCall(m.ToolCalls, materialsCall, expense.MaterialsTool) || !hasCall(m.ToolCalls, rulesCall, expense.RulesTool) {
			return nil, errors.New("报销工具请求未正确配对")
		}
		// Session uses RoleUser with a ToolCallID, not the OpenAI wire role.
		var materials expense.Materials
		var rules expense.Rules
		materialsOK, rulesOK := false, false
		for _, msg := range messages[i+1:] {
			if msg.Role != schema.RoleUser {
				continue
			}
			switch msg.ToolCallID {
			case materialsCall:
				materialsOK = travelrun.DecodeObject(msg.Content, &materials) == nil && materials.Scope == s.scope
			case rulesCall:
				rulesOK = travelrun.DecodeObject(msg.Content, &rules) == nil && rules.Version == s.scope.RuleVersion
			}
		}
		// Leave evidence absent for source errors. The host checks committed
		// receipts before it considers this candidate, and reports unavailable.
		candidate := expense.Candidate{Kind: "extract", Scope: s.scope}
		if materialsOK && rulesOK {
			candidate.Scope = materials.Scope
			candidate.RuleVersion = rules.Version
			candidate.Amount, candidate.Approval = extractMockFields(materials.Documents)
		}
		body, err := json.Marshal(candidate)
		if err != nil {
			return nil, err
		}
		return &schema.Message{Role: schema.RoleAssistant, Content: string(body)}, nil
	}
	names := map[string]bool{}
	for _, def := range defs {
		names[def.Name] = true
	}
	if len(defs) != 2 || !names[expense.MaterialsTool] || !names[expense.RulesTool] {
		return nil, errors.New("报销工具未按预期装配")
	}
	return &schema.Message{Role: schema.RoleAssistant, ToolCalls: []schema.ToolCall{
		{ID: materialsCall, Name: expense.MaterialsTool, Arguments: json.RawMessage(`{}`)},
		{ID: rulesCall, Name: expense.RulesTool, Arguments: json.RawMessage(`{}`)},
	}}, nil
}

func hasCall(calls []schema.ToolCall, id, name string) bool {
	for _, call := range calls {
		if call.ID == id && call.Name == name {
			return true
		}
	}
	return false
}

func extractMockFields(docs []expense.Document) (amount *expense.AmountFinding, approval *expense.ApprovalFinding) {
	for _, doc := range docs {
		for i, line := range doc.Lines {
			label, value, ok := strings.Cut(line, "：")
			if !ok {
				continue
			}
			evidence := expense.Evidence{Ref: doc.Ref, Line: i + 1}
			switch strings.TrimSpace(label) {
			case "价税合计":
				fields := strings.Fields(value)
				if len(fields) != 2 {
					continue
				}
				whole, decimal, ok := strings.Cut(fields[1], ".")
				u, errU := strconv.ParseUint(whole, 10, 32)
				d, errD := strconv.ParseUint(decimal, 10, 8)
				if ok && len(decimal) == 2 && errU == nil && errD == nil {
					amount = &expense.AmountFinding{Fen: int64(u*100 + d), Currency: fields[0], Evidence: evidence}
				}
			case "出差审批号":
				if number := strings.TrimSpace(value); strings.HasPrefix(number, "TR-") {
					approval = &expense.ApprovalFinding{Number: number, Evidence: evidence}
				}
			}
		}
	}
	return
}
