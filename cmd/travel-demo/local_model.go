package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"

	"github.com/caogenwang/go-tiny-claw/internal/provider"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/travel/expense"
	"github.com/caogenwang/go-tiny-claw/internal/travel/hotel"
	"github.com/caogenwang/go-tiny-claw/internal/travel/localmodel"
	travelrun "github.com/caogenwang/go-tiny-claw/internal/travel/run"
)

// LM Studio may render native calls as Markdown. Use a constrained action
// protocol for the read-only demo, with one inference per Harness turn.
type localTravelModel struct {
	client *provider.OpenAIProvider
	flow   string
}

func newLocalTravelModel(model, flow string) *localTravelModel {
	return &localTravelModel{provider.NewOpenAICompatibleProvider("http://127.0.0.1:1234/v1", "", model), flow}
}

func (p *localTravelModel) Generate(ctx context.Context, msgs []schema.Message, defs []schema.ToolDefinition) (*schema.Message, error) {
	first := len(defs) > 0 && !slices.ContainsFunc(msgs, func(m schema.Message) bool { return m.Role == schema.RoleAssistant || m.ToolCallID != "" })
	if first {
		shape := hotelActionSchema
		cue := `本轮只提取查询参数。用 city 和 area 分开城市与商圈。未提供的人数用0，未提供的字符串用空串，未提供的预算用0。每晚预算从元乘100转成分。`
		if p.flow == "expense" {
			shape = localmodel.ExpenseActionSchema
			cue = localmodel.ExpenseActionCue
		}
		msgs = slices.Clone(msgs)
		if len(msgs) > 0 && msgs[0].Role == schema.RoleSystem {
			msgs[0].Content += "\n" + cue
		}
		m, err := p.generateJSON(ctx, msgs, shape)
		if err != nil || m.Stop != "stop" {
			return m, err
		}
		var prompt string
		if len(msgs) > 0 && msgs[len(msgs)-1].Role == schema.RoleUser {
			prompt = msgs[len(msgs)-1].Content
		}
		return m, decodeLocalAction(p.flow, m, defs, prompt)
	}
	if p.flow == "expense" {
		msgs = append(localmodel.NumberedMaterials(msgs), schema.Message{Role: schema.RoleUser, Content: localmodel.ExpenseAnswerCue})
		return p.generateJSON(ctx, msgs, localmodel.ExpenseAnswerSchema)
	}
	return p.generateJSON(ctx, msgs, hotelAnswerSchema)
}

func (p *localTravelModel) generateJSON(ctx context.Context, msgs []schema.Message, shape string) (*schema.Message, error) {
	m, err := p.client.GenerateJSON(ctx, msgs, json.RawMessage(shape))
	if err != nil {
		return m, err
	}
	// Keep refusal and truncation visible to Harness. Never dispatch native calls.
	if m == nil || len(m.ToolCalls) != 0 || (m.Stop != "stop" && m.Stop != "refusal" && m.Stop != "output_limit") {
		return m, schema.ErrToolFailure
	}
	return m, nil
}

const hotelAnswerSchema = `{"type":"object","properties":{
 "kind":{"type":"string","enum":["recommend","no_offers","unavailable","clarify"]},
 "search_ref":{"type":"string"},"offer_id":{"type":"string"},"missing":{"type":"array","items":{"type":"string"}}
},"required":["kind"],"additionalProperties":false}`

var guestPhrase = regexp.MustCompile(`([0-9零一二两三四五六七八九十百千]+)\s*(?:个?人|位|名住客)|[我咱他她你]俩`)

func guestEvidence(prompt string, n int) bool {
	matches := guestPhrase.FindAllStringSubmatch(prompt, -1)
	if len(matches) != 1 || n < 1 || n > 8 {
		return false
	}
	s := matches[0][1]
	return s == fmt.Sprint(n) || (n == 2 && (s == "" || s == "两")) || s == string([]rune("一二三四五六七八")[n-1])
}

func decodeLocalAction(flow string, m *schema.Message, defs []schema.ToolDefinition, prompt string) error {
	if len(m.ToolCalls) != 0 || len(m.Content) > 1024 {
		return schema.ErrToolFailure
	}
	var calls []schema.ToolCall
	switch flow {
	case "expense":
		var a struct {
			Tools []string `json:"tools"`
		}
		if travelrun.DecodeObject(m.Content, &a) != nil || len(a.Tools) != 2 || !slices.Contains(a.Tools, expense.MaterialsTool) || !slices.Contains(a.Tools, expense.RulesTool) {
			return schema.ErrToolFailure
		}
		for _, name := range a.Tools {
			calls = append(calls, schema.ToolCall{Name: name, Arguments: json.RawMessage(`{}`)})
		}
	case "hotel":
		var q hotel.SearchQuery
		if travelrun.DecodeObject(m.Content, &q) != nil {
			return schema.ErrToolFailure
		}
		var missing []string
		if q.City == "" {
			missing = append(missing, "city")
		}
		if q.CheckIn == "" {
			missing = append(missing, "check_in")
		}
		if q.CheckOut == "" {
			missing = append(missing, "check_out")
		}
		if !guestEvidence(prompt, q.Guests) {
			missing = append(missing, "guests")
		}
		if q.NightlyBudgetFen == 0 {
			missing = append(missing, "nightly_budget_fen")
		}
		if len(missing) > 0 {
			body, _ := json.Marshal(hotel.Candidate{Kind: "clarify", Missing: missing})
			m.Content = string(body)
			return nil
		}
		calls = []schema.ToolCall{{Name: hotel.SearchTool, Arguments: json.RawMessage(m.Content)}}
	default:
		return schema.ErrToolFailure
	}
	for i, c := range calls {
		if !slices.ContainsFunc(defs, func(d schema.ToolDefinition) bool { return d.Name == c.Name }) {
			return schema.ErrToolFailure
		}
		calls[i].ID = "local_" + rand.Text()
	}
	m.ToolCalls, m.Content, m.Stop = calls, "", "tool_calls"
	return nil
}

const hotelActionSchema = `{"type":"object","properties":{"city":{"type":"string"},"area":{"type":"string"},"check_in":{"type":"string"},"check_out":{"type":"string"},"guests":{"type":"integer"},"nightly_budget_fen":{"type":"integer"},"free_cancel":{"type":"boolean"}},"required":["city","area","check_in","check_out","guests","nightly_budget_fen","free_cancel"],"additionalProperties":false}`
