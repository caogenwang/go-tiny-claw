package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"slices"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/modelcall"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/travel/hotel"
	"github.com/caogenwang/go-tiny-claw/internal/travel/localmodel"
)

const businessLocalURL = "http://127.0.0.1:1234/v1"

func (c *webRuntimeConfig) businessModelID() string {
	if m := c.BusinessLocalModel; m != nil {
		if m.QwenRawVerified {
			return "local-qwen-raw-v1:" + m.Name
		}
		return "local-json-v1:" + m.Name
	}
	return "travel-script-v1"
}

func (c *webRuntimeConfig) businessModelSpec() (modelcall.Spec, error) {
	m := c.BusinessLocalModel
	if m == nil {
		return modelcall.Spec{Backend: webHotelMockBackend{}, OutputLimit: 1024, Timeout: time.Second}, nil
	}
	// Never inherit the chat endpoint, credentials or tokenizer assumptions.
	if !c.BusinessMock || m.BaseURL != businessLocalURL || m.APIKeyFile != "" || len(c.businessModelID()) > 256 ||
		m.TimeoutSeconds < 1 || m.TimeoutSeconds > 60 || m.OutputLimit < 1 || m.OutputLimit > 4096 || m.InputTokenCeiling > 120000-m.OutputLimit {
		return modelcall.Spec{}, errWebRuntimeConfig
	}
	config := m.backendConfig("")
	constructor := modelcall.NewOpenAIBackend
	if m.QwenRawVerified {
		constructor = modelcall.NewQwenRawBackend
	}
	base, err := constructor(config)
	if err != nil {
		return modelcall.Spec{}, errWebRuntimeConfig
	}
	backend, err := newTravelLocalBackend(base)
	if err != nil {
		return modelcall.Spec{}, errWebRuntimeConfig
	}
	return modelcall.Spec{Backend: backend, OutputLimit: m.OutputLimit, Timeout: config.Timeout}, nil
}

const travelRouteSchema = `{"type":"object","properties":{
 "kind":{"type":"string","enum":["hotel","hotel_followup","expense","none"]},
 "input":{"type":"object","properties":{"city":{"type":"string"},"area":{"type":"string"},"check_in":{"type":"string"},"check_out":{"type":"string"},"guests":{"type":"integer"},"nightly_budget":{"type":"string"},"free_cancel":{"type":"boolean"}},"additionalProperties":false}
},"required":["kind"],"additionalProperties":false}`
const hotelReadSchema = `{"type":"object","properties":{"tools":{"type":"array","items":{"type":"string","enum":["` + hotel.SearchTool + `"]},"minItems":1,"maxItems":1}},"required":["tools"],"additionalProperties":false}`
const hotelResultSchema = `{"type":"object","properties":{"kind":{"type":"string","enum":["recommend","no_offers","unavailable"]},"search_ref":{"type":"string"},"offer_id":{"type":"string"}},"required":["kind"],"additionalProperties":false}`

type travelLocalPhase int

const (
	localRoute travelLocalPhase = iota
	localHotelRead
	localHotelAnswer
	localExpenseRead
	localExpenseAnswer
	localPhaseCount
)

type travelLocalBackend [localPhaseCount]*modelcall.OpenAIBackend

func newTravelLocalBackend(base *modelcall.OpenAIBackend) (*travelLocalBackend, error) {
	b := new(travelLocalBackend)
	for phase, shape := range [localPhaseCount]string{
		localRoute: travelRouteSchema, localHotelRead: hotelReadSchema, localHotelAnswer: hotelResultSchema,
		localExpenseRead: localmodel.ExpenseActionSchema, localExpenseAnswer: localmodel.ExpenseAnswerSchema,
	} {
		variant, err := base.WithJSONSchema(shape)
		if err != nil {
			return nil, err
		}
		b[phase] = variant
	}
	return b, nil
}

type travelLocalTurn struct {
	backend *modelcall.OpenAIBackend
	view    []schema.Message
	action  bool
}

// The child shares a session with its route. Only the suffix after the
// host's child prompt identifies whether this is an action or an answer.
func (b *travelLocalBackend) turn(msgs []schema.Message, defs []schema.ToolDefinition) (travelLocalTurn, error) {
	if len(msgs) < 2 || msgs[0].Role != schema.RoleSystem {
		return travelLocalTurn{}, modelcall.ErrModelProtocol
	}
	last := len(msgs) - 1
	for last > 0 && (msgs[last].Role != schema.RoleUser || msgs[last].ToolCallID != "") {
		last--
	}
	if last == 0 {
		return travelLocalTurn{}, modelcall.ErrModelProtocol
	}
	if len(defs) == 0 {
		if last != len(msgs)-1 {
			return travelLocalTurn{}, modelcall.ErrModelProtocol
		}
		return travelLocalTurn{backend: b[localRoute], view: msgs}, nil
	}
	var read, answer travelLocalPhase
	var cue string
	switch {
	case len(defs) == 1 && defs[0].Name == hotel.SearchTool && msgs[last].Content == webHotelChildPrompt:
		read, answer, cue = localHotelRead, localHotelAnswer, `本轮只输出 {"tools":["`+hotel.SearchTool+`"]}。`
	case expenseDefinitions(defs) && msgs[last].Content == expenseChildPrompt:
		read, answer, cue = localExpenseRead, localExpenseAnswer, localmodel.ExpenseActionCue
	default:
		return travelLocalTurn{}, modelcall.ErrModelProtocol
	}
	suffix := msgs[last+1:]
	if len(suffix) == 0 {
		view := slices.Clone(msgs)
		view[0].Content += "\n" + cue
		return travelLocalTurn{backend: b[read], view: view, action: true}, nil
	}
	if len(suffix) != 1+len(defs) || suffix[0].Role != schema.RoleAssistant || len(suffix[0].ToolCalls) != len(defs) {
		return travelLocalTurn{}, modelcall.ErrModelProtocol
	}
	for i, call := range suffix[0].ToolCalls {
		result := suffix[i+1]
		if result.Role != schema.RoleUser || call.ID == "" || result.ToolCallID != call.ID || string(call.Arguments) != "{}" {
			return travelLocalTurn{}, modelcall.ErrModelProtocol
		}
	}
	if answer == localExpenseAnswer {
		msgs = append(localmodel.NumberedMaterials(msgs), schema.Message{Role: schema.RoleUser, Content: localmodel.ExpenseAnswerCue})
	}
	return travelLocalTurn{backend: b[answer], view: msgs}, nil
}

func (b *travelLocalBackend) InputUpperBound(ctx context.Context, msgs []schema.Message, defs []schema.ToolDefinition) (int, error) {
	turn, err := b.turn(msgs, defs)
	if err != nil {
		return 0, err
	}
	return turn.backend.InputUpperBound(ctx, turn.view, nil)
}

func (b *travelLocalBackend) GenerateBounded(ctx context.Context, msgs []schema.Message, defs []schema.ToolDefinition, limit int) (modelcall.Reply, error) {
	turn, err := b.turn(msgs, defs)
	if err != nil {
		return modelcall.Reply{ResourcesClosed: true}, err
	}
	r, err := turn.backend.GenerateBounded(ctx, turn.view, nil, limit)
	if err != nil {
		return r, err
	}
	if !r.UsageComplete {
		return r, modelcall.ErrModelProtocol
	}
	if turn.action {
		err = boundReadAction(r.Message, defs)
	}
	return r, err
}

// No model-supplied arguments, identifiers or partial batches reach Harness.
func boundReadAction(m *schema.Message, defs []schema.ToolDefinition) error {
	if len(m.Content) > 1024 {
		return modelcall.ErrModelResponseSize
	}
	fields := webHotelObject([]byte(m.Content), "tools")
	var names []string
	if json.Unmarshal(fields["tools"], &names) != nil || len(names) != len(defs) || len(names) == 0 {
		return modelcall.ErrModelProtocol
	}
	var calls []schema.ToolCall
	for i, name := range names {
		if slices.Contains(names[:i], name) || !slices.ContainsFunc(defs, func(d schema.ToolDefinition) bool { return d.Name == name }) {
			return modelcall.ErrModelProtocol
		}
		calls = append(calls, schema.ToolCall{ID: "local_" + rand.Text(), Name: name, Arguments: json.RawMessage(`{}`)})
	}
	m.Content, m.Stop, m.ToolCalls = "", "tool_calls", calls
	return nil
}
