package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/executor"
	"github.com/caogenwang/go-tiny-claw/internal/platform/modelcall"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
	evidence "github.com/caogenwang/go-tiny-claw/internal/travel/run"
)

// Test-only contract. A single synthetic slot keeps the query, private
// receipt and public DTO separate without introducing a booking API.
const (
	roomQuery    = "查询明天十点能坐六人的会议室"
	roomPrompt   = "按宿主绑定时段只读查询会议室。"
	roomToolName = "find_meeting_rooms"
	roomBinding  = `{"slot":"tomorrow-10","seats":6}`
	roomRoute    = `{"kind":"meeting_room"}`
	roomReceipt  = `{"slot":"tomorrow-10","seats":6,"id":"private-42","name":"青山","capacity":8}`
	roomAnswer   = `{"kind":"available","id":"private-42"}`
)

type roomTool struct{ binding string }

func (roomTool) Name() string { return roomToolName }
func (roomTool) Definition() schema.ToolDefinition {
	return schema.ToolDefinition{Name: roomToolName, Description: "查询空闲会议室", InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}}
}
func (roomTool) Spec() tools.ToolSpec { return tools.ToolSpec{} }
func (roomTool) Meta() schema.ToolMeta {
	return schema.ToolMeta{SideEffect: schema.SideEffectRead, Idempotent: true, Timeout: time.Second}
}
func (r roomTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if r.binding != roomBinding || string(args) != "{}" {
		return "", executor.ErrConfig
	}
	return roomReceipt, nil
}

func roomAdapter() webBusinessAdapter {
	key := executor.Capability{Name: "meeting_room", Version: 2}
	return webBusinessAdapter{
		registration: executor.BusinessRegistration{Capability: key, ToolNames: []string{roomToolName},
			Factory: func(ctx context.Context, p auth.Principal, binding json.RawMessage) (business.Business, error) {
				if ctx.Err() != nil || p != webOwner || string(binding) != roomBinding {
					return business.Business{}, executor.ErrConfig
				}
				tool := roomTool{binding: string(binding)}
				return business.Business{Name: "room-fixture", Prompt: business.PromptLayers{Role: "只读查询会议室"},
					Tools: func(string) []tools.BaseTool { return []tools.BaseTool{tool} }, Policy: evidence.ReadOnlyPolicy(roomToolName)}, nil
			},
		},
		route: func(_ *storage.BusinessClaim, prompt, answer string) *storage.BusinessCandidate {
			if prompt != roomQuery || answer != roomRoute {
				return nil
			}
			return &storage.BusinessCandidate{Capability: key.Name, CapabilityVersion: key.Version, Kind: "routed", Binding: json.RawMessage(roomBinding), ChildPrompt: roomPrompt}
		},
		project: func(b *storage.BusinessClaim, r evidence.Result) *storage.BusinessCandidate {
			if string(b.Binding) != roomBinding || len(r.Receipts) != 1 || r.Candidate != roomAnswer {
				return nil
			}
			read := r.Receipts[0]
			if read.Name != roomToolName || string(read.Arguments) != "{}" || read.Output != roomReceipt {
				return nil
			}
			var item struct {
				Name     string
				Capacity int
			}
			if json.Unmarshal([]byte(read.Output), &item) != nil {
				return nil
			}
			data, _ := json.Marshal(struct {
				Mock     bool   `json:"mock"`
				Room     string `json:"room"`
				Capacity int    `json:"capacity"`
			}{true, item.Name, item.Capacity})
			return &storage.BusinessCandidate{Capability: key.Name, CapabilityVersion: key.Version, Kind: "room_available", Data: data}
		},
	}
}

// Use the existing script for travel; the fixture can only recognize a room
// turn if the registry gave it exactly the expected tool set.
type roomScript struct {
	webHotelMockBackend
	calls atomic.Int32
}

func (s *roomScript) GenerateBounded(ctx context.Context, msgs []schema.Message, defs []schema.ToolDefinition, limit int) (modelcall.Reply, error) {
	s.calls.Add(1)
	reply := modelcall.Reply{ResourcesClosed: true}
	input, err := s.InputUpperBound(ctx, msgs, defs)
	if err != nil {
		return reply, err
	}
	if len(msgs) == 0 {
		return reply, modelcall.ErrModelProtocol
	}
	last := msgs[len(msgs)-1]
	msg := schema.Message{Role: schema.RoleAssistant}
	switch {
	case len(defs) == 0 && last.Content == roomQuery:
		msg.Content = roomRoute
	case len(defs) == 1 && defs[0].Name == roomToolName:
		switch {
		case last.Content == roomPrompt && last.ToolCallID == "":
			msg.ToolCalls = []schema.ToolCall{{ID: "room-read", Name: roomToolName, Arguments: json.RawMessage(`{}`)}}
		case last.ToolCallID == "room-read" && last.Content == roomReceipt:
			msg.Content = roomAnswer
		default:
			return reply, modelcall.ErrModelProtocol
		}
	default:
		return s.webHotelMockBackend.GenerateBounded(ctx, msgs, defs, limit)
	}
	body, err := json.Marshal(msg)
	if err != nil || len(body) > limit {
		return reply, modelcall.ErrOutputLimit
	}
	msg.Usage = &schema.Usage{PromptTokens: input, CompletionTokens: len(body)}
	reply.Message, reply.UsageComplete = &msg, true
	return reply, nil
}

func roomConfig(grants grantReader, adapters ...webBusinessAdapter) (*executor.BusinessConfig, error) {
	spec := modelcall.Spec{Backend: &roomScript{}, OutputLimit: 1024, Timeout: time.Second}
	cfg, err := travelBusinessWithAdapters(func() time.Time { return webHotelTestAcceptedAt }, grants, spec, true, adapters...)
	if err == nil {
		cfg.RoutePrompt.Playbook += "\n只读会议室查询返回 " + roomRoute
	}
	return cfg, err
}

func TestRoomAdapterIsolation(t *testing.T) {
	a := roomAdapter()
	key := a.registration.Capability
	if _, err := roomConfig(nil, a, a); !errors.Is(err, executor.ErrConfig) {
		t.Fatal("duplicate registration", err)
	}
	for _, change := range []func(*webBusinessAdapter){
		func(a *webBusinessAdapter) { a.route = nil },
		func(a *webBusinessAdapter) { a.project = nil },
		func(a *webBusinessAdapter) { a.registration.RequiresSelection = true },
	} {
		invalid := a
		change(&invalid)
		if _, err := roomConfig(nil, invalid); !errors.Is(err, executor.ErrConfig) {
			t.Fatal("unsupported adapter registered", err)
		}
	}
	production, err := webHotelBusinessWithClock(func() time.Time { return webHotelTestAcceptedAt })
	if err != nil {
		t.Fatal(err)
	}
	work, trace := webHotelTestDir(t), webHotelTestDir(t)
	if _, err := production.Registry.Prepare(t.Context(), webOwner, work, trace, key, json.RawMessage(roomBinding), production.RoutePrompt); err == nil {
		t.Fatal("test tool registered in production")
	}
	cfg, err := roomConfig(nil, a)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		key     executor.Capability
		owner   auth.Principal
		binding string
	}{
		{executor.Capability{Name: key.Name, Version: 1}, webOwner, roomBinding},
		{key, auth.Principal{TenantID: webOwner.TenantID, UserID: "other"}, roomBinding},
		{key, webOwner, ""},
		{key, webOwner, `{"slot":"other"}`},
	} {
		if _, err := cfg.Registry.Prepare(t.Context(), tc.owner, work, trace, tc.key, json.RawMessage(tc.binding), cfg.RoutePrompt); err == nil {
			t.Fatal("invalid room capability or binding")
		}
	}
	b, err := cfg.Registry.Prepare(t.Context(), webOwner, work, trace, key, json.RawMessage(roomBinding), cfg.RoutePrompt)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, args string }{{"read_file", "{}"}, {"get_expense_materials", "{}"}, {"search_hotel_offers", "{}"}, {roomToolName, `{"seats":1}`}} {
		if b.Policy(t.Context(), policy.Call{Tool: tc.name, Known: true, Arguments: json.RawMessage(tc.args)}).Decision != policy.Deny {
			t.Fatal("foreign tool or changed query allowed")
		}
	}
}

func TestRoomAdapterEvidence(t *testing.T) {
	a := roomAdapter()
	cfg, err := roomConfig(nil, a)
	if err != nil {
		t.Fatal(err)
	}
	execute := controlledTravelRun(t, cfg)
	work, trace := webHotelTestDir(t), webHotelTestDir(t)
	parent := webHotelTestClaim(run.BusinessRoute, "parent", 1)
	parent.Owner, parent.Prompt = webOwner, roomQuery
	ev, route := execute(work, trace, parent)
	if route == nil || route.ChildPrompt != roomPrompt || string(route.Binding) != roomBinding {
		t.Fatal("missing bound child")
	}
	reject := func(c storage.ClaimedRun, events storage.ClaimedEvidence) {
		t.Helper()
		if got, err := cfg.Verify(t.Context(), c, events); err != nil || got != nil {
			t.Fatal("published invalid evidence", got, err)
		}
	}
	for _, prompt := range []string{roomQuery + "并预订", roomQuery + "以及酒店", "查询其他时段"} {
		changed := parent
		changed.Prompt = prompt
		reject(changed, ev)
	}
	other := a
	other.registration.Capability.Name = "other"
	other.route = func(*storage.BusinessClaim, string, string) *storage.BusinessCandidate {
		c := *route
		c.Capability = "other"
		return &c
	}
	ambiguous, err := roomConfig(nil, a, other)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ambiguous.Verify(t.Context(), parent, ev); err != nil || got != nil {
		t.Fatal("ambiguous route", got, err)
	}
	for _, bad := range []func(*storage.BusinessCandidate){
		func(c *storage.BusinessCandidate) { c.Capability = webHotelCapability },
		func(c *storage.BusinessCandidate) { c.CapabilityVersion++ },
	} {
		invalid := a
		invalid.route = func(*storage.BusinessClaim, string, string) *storage.BusinessCandidate {
			c := *route
			bad(&c)
			return &c
		}
		if got := verifyAdditionalBusiness([]webBusinessAdapter{invalid}, parent, ev, nil); got != nil {
			t.Fatal("wrong candidate authority", got)
		}
	}

	child := webHotelTestClaim(run.BusinessReadOnly, "child", ev.EndSeq)
	child.Owner, child.Prompt = webOwner, route.ChildPrompt
	child.Business.Capability, child.Business.CapabilityVersion, child.Business.Binding = route.Capability, route.CapabilityVersion, route.Binding
	ev, card := execute(work, trace, child)
	if card == nil || card.Kind != "room_available" || strings.Contains(string(card.Data), "private-42") {
		t.Fatal("bad projection")
	}
	for _, bad := range []func(*storage.BusinessCandidate){
		func(c *storage.BusinessCandidate) { c.Capability = expenseCapability },
		func(c *storage.BusinessCandidate) { c.CapabilityVersion++ },
	} {
		invalid := a
		invalid.project = func(*storage.BusinessClaim, evidence.Result) *storage.BusinessCandidate {
			c := *card
			bad(&c)
			return &c
		}
		if got := verifyAdditionalBusiness([]webBusinessAdapter{invalid}, child, ev, nil); got != nil {
			t.Fatal("invalid child projection", got)
		}
	}
	for _, change := range []func(*storage.ClaimedRun){
		func(c *storage.ClaimedRun) { c.BeforeSeq++ }, func(c *storage.ClaimedRun) { c.Binding.RunID = "other" },
		func(c *storage.ClaimedRun) { c.Business.Authorized = false }, func(c *storage.ClaimedRun) { c.Business.CapabilityVersion++ },
		func(c *storage.ClaimedRun) { c.Business.Draft = json.RawMessage(`{"guests":2}`) },
		func(c *storage.ClaimedRun) { c.Business.Grant = expenseTestGrant("EXP-1001") },
		func(c *storage.ClaimedRun) { c.Business.SelectionRequested = true }, func(c *storage.ClaimedRun) { c.Business.Binding = json.RawMessage(`{}`) },
	} {
		changed, claim := child, *child.Business
		changed.Business = &claim
		change(&changed)
		reject(changed, ev)
	}
	for i, event := range ev.Events {
		if event.Type != session.TypeToolResult {
			continue
		}
		var receipt session.ToolResult
		if err := event.Decode(&receipt); err != nil {
			t.Fatal(err)
		}
		receipt.Output = strings.Replace(receipt.Output, "private-42", "other", 1)
		ev.Events[i].Data = webHotelJSON(t, receipt)
		reject(child, ev)
		return
	}
	t.Fatal("no tool receipt")
}
