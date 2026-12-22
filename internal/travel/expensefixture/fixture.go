// Package expensefixture contains synthetic data only. It grants no access.
package expensefixture

import (
	"context"
	"strconv"
	"strings"

	"github.com/caogenwang/go-tiny-claw/internal/travel/expense"
)

type Source struct {
	Scope    expense.Scope
	Scenario string
}

func (s Source) ReadMaterials(ctx context.Context, scope expense.Scope) (expense.Materials, error) {
	if err := ctx.Err(); err != nil {
		return expense.Materials{}, err
	}
	if scope != s.Scope || s.Scenario == "materials-unavailable" {
		return expense.Materials{}, expense.ErrUnavailable
	}
	invoice := expense.Document{Ref: "mock-invoice-1", Lines: []string{
		"电子发票（模拟）", "不含税小计：CNY 1200.00", "税额：CNY 85.60", "价税合计：CNY 1285.60",
	}}
	if s.Scenario == "ambiguous" {
		invoice.Lines[3] = "价税合计：CNY 128S.60"
	}
	m := expense.Materials{Scope: scope, ApprovalInventory: "missing", Documents: []expense.Document{invoice}}
	if s.Scenario != "missing" {
		m.ApprovalInventory = "present"
		m.Documents = append(m.Documents, expense.Document{Ref: "mock-trip-1", Lines: []string{
			"差旅申请回执（模拟）", "出差审批号：TR-4107",
		}})
	}
	return m, nil
}

func (s Source) ReadRules(ctx context.Context, version string) (expense.Rules, error) {
	if err := ctx.Err(); err != nil {
		return expense.Rules{}, err
	}
	if version != s.Scope.RuleVersion || s.Scenario == "rules-unavailable" {
		return expense.Rules{}, expense.ErrUnavailable
	}
	return expense.Rules{Version: version, Currency: "CNY", LimitFen: 200_000, RequiresApproval: true}, nil
}

func ExtractFields(docs []expense.Document) (amount *expense.AmountFinding, approval *expense.ApprovalFinding) {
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
