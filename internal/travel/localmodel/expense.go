// Package localmodel defines the read-only structured protocol shared by local travel clients.
package localmodel

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/travel/expense"
	travelrun "github.com/caogenwang/go-tiny-claw/internal/travel/run"
)

const ExpenseActionSchema = `{"type":"object","properties":{"tools":{"type":"array","items":{"type":"string","enum":["get_expense_materials","get_expense_rules"]},"minItems":2,"maxItems":2}},"required":["tools"],"additionalProperties":false}`
const ExpenseActionCue = `本轮只列出要调用的两个只读工具 get_expense_materials 和 get_expense_rules。`
const ExpenseAnswerCue = `从上述回执提取。价税合计从元乘以100换算成整数分。evidence.line 必须复制该原文前的行号，不确定或不存在的字段省略。`

const evidenceSchema = `{"type":"object","properties":{"ref":{"type":"string"},"line":{"type":"integer"}},"required":["ref","line"],"additionalProperties":false}`
const ExpenseAnswerSchema = `{"type":"object","properties":{
 "kind":{"type":"string","enum":["extract"]},"case_id":{"type":"string"},"material_version":{"type":"string"},"rule_version":{"type":"string"},
 "amount":{"type":"object","properties":{"fen":{"type":"integer"},"currency":{"type":"string"},"evidence":` + evidenceSchema + `},"required":["fen","currency","evidence"],"additionalProperties":false},
 "approval":{"type":"object","properties":{"number":{"type":"string"},"evidence":` + evidenceSchema + `},"required":["number","evidence"],"additionalProperties":false}
},"required":["kind","case_id","material_version","rule_version"],"additionalProperties":false}`

// NumberedMaterials changes only the model view. Verification reads the original receipt.
func NumberedMaterials(msgs []schema.Message) []schema.Message {
	out := slices.Clone(msgs)
	for i, m := range out {
		if m.Role != schema.RoleUser || m.ToolCallID == "" {
			continue
		}
		var materials expense.Materials
		if travelrun.DecodeObject(m.Content, &materials) != nil || len(materials.Documents) == 0 {
			continue
		}
		for _, doc := range materials.Documents {
			for j, line := range doc.Lines {
				doc.Lines[j] = fmt.Sprintf("第%d行：%s", j+1, line)
			}
		}
		raw, _ := json.Marshal(materials)
		out[i].Content = string(raw)
	}
	return out
}
