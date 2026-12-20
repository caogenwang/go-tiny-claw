// Package expense validates read-only travel expense prechecks against OCR evidence.
package expense

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"

	travelrun "github.com/caogenwang/go-tiny-claw/internal/travel/run"
)

const (
	MaterialsTool  = "get_expense_materials"
	RulesTool      = "get_expense_rules"
	Draft          = "precheck_draft"
	NeedsMaterials = "needs_materials"
	NeedsReview    = "needs_review"
)

var ErrUnavailable = errors.New("预审执行失败：未取得本次单据的完整材料或规则回执")

// Scope is bound by the host. The model cannot supply it as a tool argument.
type Scope struct {
	CaseID          string `json:"case_id"`
	MaterialVersion string `json:"material_version"`
	RuleVersion     string `json:"rule_version"`
}

type Document struct {
	Ref   string   `json:"ref"`
	Lines []string `json:"lines"` // Stable one-based line positions.
}

type Materials struct {
	Scope
	// For this mock, the authoritative inventory can explicitly report absence.
	// Not extracting a number from OCR is not evidence of absence.
	ApprovalInventory string     `json:"approval_inventory"` // present, missing, unknown
	Documents         []Document `json:"documents"`
}

type Rules struct {
	Version          string `json:"version"`
	Currency         string `json:"currency"`
	LimitFen         int64  `json:"limit_fen"`
	RequiresApproval bool   `json:"requires_approval"`
}

type MaterialSource interface {
	ReadMaterials(context.Context, Scope) (Materials, error)
}

type RuleSource interface {
	ReadRules(context.Context, string) (Rules, error)
}

type Evidence struct {
	Ref  string `json:"ref"`
	Line int    `json:"line"`
}

type AmountFinding struct {
	Fen      int64    `json:"fen"`
	Currency string   `json:"currency"`
	Evidence Evidence `json:"evidence"`
}

type ApprovalFinding struct {
	Number   string   `json:"number"`
	Evidence Evidence `json:"evidence"`
}

type Candidate struct {
	Kind string `json:"kind"`
	Scope
	Amount   *AmountFinding   `json:"amount,omitempty"`
	Approval *ApprovalFinding `json:"approval,omitempty"`
}

type Outcome struct {
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
	Scope
	Amount   *AmountFinding   `json:"amount,omitempty"`
	Approval *ApprovalFinding `json:"approval,omitempty"`
	Missing  []string         `json:"missing,omitempty"`
}

var (
	moneyLine    = regexp.MustCompile(`^价税合计\s*[：:]\s*(CNY|RMB|¥|￥|USD)\s*([0-9]{1,8})[.]([0-9]{2})$`)
	approvalLine = regexp.MustCompile(`^出差审批号\s*[：:]\s*(TR-[0-9]{4,12})$`)
)

// Validate builds the result from this Run's committed evidence, not a model
// verdict or a fixture answer key. Ambiguous OCR is never silently normalized.
func Validate(input travelrun.Result, scope Scope) (Outcome, error) {
	materials, rules, err := readEvidence(input.Receipts, scope)
	if err != nil {
		return Outcome{}, err
	}
	review := func(reason string) (Outcome, error) {
		return Outcome{Kind: NeedsReview, Reason: reason, Scope: scope}, nil
	}
	var c Candidate
	if len(input.Candidate) > 2048 || travelrun.DecodeObject(input.Candidate, &c) != nil || c.Kind != "extract" {
		return review("invalid_candidate")
	}
	if c.Scope != scope {
		return review("scope_mismatch")
	}
	if rules.RequiresApproval && materials.ApprovalInventory == "missing" {
		if _, count := uniqueLine(materials.Documents, "出差审批号"); count != 0 {
			return review("approval_inventory_conflict")
		}
		return Outcome{Kind: NeedsMaterials, Reason: "approval_missing", Scope: scope, Missing: []string{"approval_number"}}, nil
	}
	evidence, count := uniqueLine(materials.Documents, "价税合计")
	if count != 1 {
		return review("amount_unverifiable")
	}
	parts := moneyLine.FindStringSubmatch(evidence.text)
	if parts == nil {
		return review("amount_unverifiable")
	}
	units, _ := strconv.ParseInt(parts[2], 10, 64) // Bounded by the regex.
	fraction, _ := strconv.ParseInt(parts[3], 10, 64)
	currency := parts[1]
	if currency == "RMB" || currency == "¥" || currency == "￥" {
		currency = "CNY"
	}
	amount := AmountFinding{Fen: units*100 + fraction, Currency: currency, Evidence: evidence.Evidence}
	if c.Amount == nil || *c.Amount != amount || amount.Fen <= 0 {
		return review("amount_evidence_mismatch")
	}
	if amount.Currency != rules.Currency || amount.Fen > rules.LimitFen {
		return review("rule_not_satisfied")
	}
	var approval *ApprovalFinding
	if rules.RequiresApproval {
		line, count := uniqueLine(materials.Documents, "出差审批号")
		parts := approvalLine.FindStringSubmatch(line.text)
		if count != 1 || parts == nil || materials.ApprovalInventory != "present" {
			return review("approval_unverifiable")
		}
		approval = &ApprovalFinding{Number: parts[1], Evidence: line.Evidence}
		if c.Approval == nil || *c.Approval != *approval {
			return review("approval_evidence_mismatch")
		}
	}
	return Outcome{Kind: Draft, Reason: "evidence_and_rules_checked", Scope: scope, Amount: &amount, Approval: approval}, nil
}

type locatedLine struct {
	Evidence
	text string
}

func uniqueLine(docs []Document, label string) (found locatedLine, count int) {
	for _, d := range docs {
		for i, line := range d.Lines {
			if text := strings.TrimSpace(line); strings.HasPrefix(text, label) {
				found = locatedLine{Evidence{Ref: d.Ref, Line: i + 1}, text}
				count++
			}
		}
	}
	return found, count
}

func readEvidence(receipts []travelrun.Receipt, expected Scope) (Materials, Rules, error) {
	var materials Materials
	var rules Rules
	seen := map[string]string{}
	for _, r := range receipts {
		if r.Name != MaterialsTool && r.Name != RulesTool {
			continue
		}
		if !emptyArgs(r.Arguments) || len(r.Output) > travelrun.MaxReceiptBytes {
			return Materials{}, Rules{}, ErrUnavailable
		}
		if previous, exists := seen[r.Name]; exists {
			if previous != r.Output {
				return Materials{}, Rules{}, ErrUnavailable
			}
			continue
		}
		seen[r.Name] = r.Output
		switch r.Name {
		case MaterialsTool:
			if travelrun.DecodeObject(r.Output, &materials) != nil || !validMaterials(materials, expected) {
				return Materials{}, Rules{}, ErrUnavailable
			}
		case RulesTool:
			if travelrun.DecodeObject(r.Output, &rules) != nil || !validRules(rules, expected.RuleVersion) {
				return Materials{}, Rules{}, ErrUnavailable
			}
		}
	}
	if len(seen) != 2 {
		return Materials{}, Rules{}, ErrUnavailable
	}
	return materials, rules, nil
}

func validMaterials(m Materials, expected Scope) bool {
	if m.Scope != expected || m.CaseID == "" || m.MaterialVersion == "" || m.RuleVersion == "" ||
		(m.ApprovalInventory != "present" && m.ApprovalInventory != "missing" && m.ApprovalInventory != "unknown") {
		return false
	}
	seen := map[string]bool{}
	for _, d := range m.Documents {
		if d.Ref == "" || seen[d.Ref] || len(d.Lines) == 0 {
			return false
		}
		seen[d.Ref] = true
	}
	return true
}

func validRules(r Rules, version string) bool {
	return version != "" && r.Version == version && r.Currency == "CNY" && r.LimitFen > 0
}
