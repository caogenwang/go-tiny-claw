package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/executor"
	"github.com/caogenwang/go-tiny-claw/internal/platform/modelcall"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
	"github.com/caogenwang/go-tiny-claw/internal/provider"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/travel/expense"
	"github.com/caogenwang/go-tiny-claw/internal/travel/hotel"
	"github.com/caogenwang/go-tiny-claw/internal/travel/localmodel"
)

func localTravelConfig(name string) *webRuntimeConfig {
	c := runtimeConfigFixture()
	c.BusinessMock = true
	c.BusinessLocalModel = &webModelConfig{BaseURL: businessLocalURL, Name: name, BoundsVerified: true, InputTokenCeiling: 4096, OutputLimit: 512, TimeoutSeconds: 25, MaxRequestBytes: 65536, MaxResponseBytes: 65536}
	return c
}

func TestWebBusinessModelConfig(t *testing.T) {
	c := runtimeConfigFixture()
	c.BusinessMock = true
	spec, err := c.businessModelSpec()
	if _, ok := spec.Backend.(webHotelMockBackend); !ok || err != nil {
		t.Fatal("script default lost", err)
	}
	local := localTravelConfig(c.Model.Name)
	if local.validate() != nil || local.businessModelID() == c.businessModelID() || local.businessModelID() == local.Model.Name {
		t.Fatal("missing local model isolation")
	}
	for _, change := range []func(*webRuntimeConfig){
		func(c *webRuntimeConfig) { c.BusinessMock = false },
		func(c *webRuntimeConfig) { c.BusinessLocalModel.BaseURL = "https://example.invalid/v1" },
		func(c *webRuntimeConfig) { c.BusinessLocalModel.APIKeyFile = "/not-read/key" },
		func(c *webRuntimeConfig) { c.BusinessLocalModel.BoundsVerified = false },
		func(c *webRuntimeConfig) { c.BusinessLocalModel.InputTokenCeiling = 120000 },
		func(c *webRuntimeConfig) { c.BusinessLocalModel.TimeoutSeconds = 61 },
	} {
		c := localTravelConfig("fixture")
		change(c)
		if !errors.Is(c.validate(), errWebRuntimeConfig) {
			t.Fatal("accepted invalid model settings")
		}
	}
}

func TestWebBoundReadAction(t *testing.T) {
	defs := []schema.ToolDefinition{{Name: expense.MaterialsTool}, {Name: expense.RulesTool}}
	for _, raw := range []string{`{"tools":["get_expense_rules"]}`, `{"tools":["get_expense_rules","get_expense_rules"]}`, `{"tools":["get_expense_rules","unknown"]}`, `{"tools":["get_expense_rules","get_expense_materials"],"case_id":"other"}`} {
		m := &schema.Message{Content: raw}
		if boundReadAction(m, defs) == nil || len(m.ToolCalls) != 0 {
			t.Fatal("invalid batch reached tools")
		}
	}
}

type localTravelCase struct{ name, prompt, key, kind, outcome string }

var localTravelCases = []localTravelCase{
	{"hotel", "北京国贸酒店，明天到后天，两个人，每晚预算600元", "", "hotel_recommendation", ""},
	{"clarify", "北京国贸酒店，明天到后天，每晚预算600元", "", "needs_input", "guests"},
	{"selection", "帮我预审选中的报销单", "", "needs_input", "selection_ref"},
	{"expense", "帮我预审选中的报销单", "EXP-1001", "expense_precheck", expense.Draft},
	{"missing", "帮我预审选中的报销单", "EXP-1002", "expense_precheck", expense.NeedsMaterials},
	{"ambiguous", "帮我预审选中的报销单", "EXP-1003", "expense_precheck", expense.NeedsReview},
}

func checkTravelEvents(t *testing.T, ev storage.ClaimedEvidence, wantCalls, wantTools int) {
	t.Helper()
	var calls, tools, tokens int
	for _, e := range ev.Events {
		switch e.Type {
		case session.TypeAssistantMessage:
			var m session.AssistantMessage
			if e.Decode(&m) != nil || m.Usage == nil {
				t.Fatal("missing model usage")
			}
			calls++
			tokens += m.Usage.PromptTokens + m.Usage.CompletionTokens
			for _, call := range m.ToolCalls {
				if string(call.Arguments) != "{}" {
					t.Fatal("model supplied arguments")
				}
			}
		case session.TypeToolResult:
			var receipt session.ToolResult
			if e.Decode(&receipt) != nil || receipt.IsError || strings.Contains(receipt.Output, "第4行：") {
				t.Fatal("invalid or altered receipt")
			}
			tools++
		}
	}
	t.Logf("model_calls=%d tool_results=%d total_tokens=%d", calls, tools, tokens)
	if calls != wantCalls || tools != wantTools || tokens < 1 {
		t.Fatal("stage counts or usage mismatch")
	}
}

// Check each real Harness view against the raw profile without sending it.
// The simulated chat server still handles generation and accounting.
type rawPreflightFixture struct {
	modelcall.Backend
	raw modelcall.Backend
	t   *testing.T
}

func (f rawPreflightFixture) InputUpperBound(ctx context.Context, msgs []schema.Message, defs []schema.ToolDefinition) (int, error) {
	bound, err := f.raw.InputUpperBound(ctx, msgs, defs)
	if err != nil || bound < 1 || bound > 3584 {
		f.t.Errorf("raw preflight failed: messages=%d bound=%d err=%v", len(msgs), bound, err)
	} else {
		f.t.Logf("raw prompt byte bound=%d", bound)
	}
	return f.Backend.InputUpperBound(ctx, msgs, defs)
}

func checkTravelCase(t *testing.T, c *webRuntimeConfig, tc localTravelCase, base *modelcall.OpenAIBackend) {
	t.Helper()
	checkTravelFlow(t, c.businessModelID(), tc, func(access *expenseAccess) travelTestRun {
		cfg, err := c.travelBusiness(func() time.Time { return webHotelTestAcceptedAt }, access)
		if err != nil {
			t.Fatal(err)
		}
		if base != nil {
			cfg.Main.Backend, err = newTravelLocalBackend(base)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := qwenTravelConfig().businessModelSpec()
			if err != nil {
				t.Fatal(err)
			}
			cfg.Main.Backend = rawPreflightFixture{cfg.Main.Backend, raw.Backend, t}
		}
		return controlledTravelRun(t, cfg)
	})
}

func checkTravelFlow(t *testing.T, model string, tc localTravelCase, setup func(*expenseAccess) travelTestRun) {
	t.Helper()
	parent := webHotelTestClaim(run.BusinessRoute, "route", 1)
	parent.Model, parent.Prompt = model, tc.prompt
	access := &expenseAccess{owner: parent.Owner}
	if tc.key != "" {
		access.grant = expenseTestGrant(tc.key)
		parent.Business.Capability, parent.Business.CapabilityVersion = expenseCapability, expenseVersion
		parent.Business.Grant, parent.Business.SelectionRequested = access.grant, true
	}
	execute := setup(access)
	work, trace := webHotelTestDir(t), webHotelTestDir(t)
	evidence, route := execute(work, trace, parent)
	checkTravelEvents(t, evidence, 1, 0)
	if tc.kind == "" {
		if route != nil {
			t.Fatal("published ungrounded route")
		}
		return
	}
	if route == nil {
		for _, event := range evidence.Events {
			var msg session.AssistantMessage
			if event.Type != session.TypeAssistantMessage || event.Decode(&msg) != nil {
				continue
			}
			var got, want struct {
				Kind  string
				Input map[string]json.RawMessage
			}
			if json.Unmarshal([]byte(msg.Content), &got) == nil && json.Unmarshal([]byte(webTravelMockRoute(tc.prompt)), &want) == nil {
				t.Logf("kind_match=%t", got.Kind == want.Kind)
				for _, key := range []string{"city", "area", "check_in", "check_out", "guests", "nightly_budget", "free_cancel"} {
					if string(got.Input[key]) != string(want.Input[key]) {
						t.Logf("different field=%s provided=%t expected=%t", key, got.Input[key] != nil, want.Input[key] != nil)
					}
				}
			}
		}
		t.Fatal("no verified route")
	}
	if tc.kind == "needs_input" {
		if route.Kind != tc.kind || string(route.Data) != `{"missing":["`+tc.outcome+`"]}` {
			t.Fatal("wrong clarification")
		}
		return
	}
	if route.Kind != "routed" {
		t.Fatal("not routed")
	}
	child := webHotelTestClaim(run.BusinessReadOnly, "child", evidence.EndSeq)
	child.Model, child.Prompt = parent.Model, route.ChildPrompt
	child.Business.Capability, child.Business.CapabilityVersion, child.Business.Binding = route.Capability, route.CapabilityVersion, route.Binding
	child.Business.Grant, child.Business.SelectionRequested = access.grant, tc.key != ""
	evidence, card := execute(work, trace, child)
	wantTools := 1
	if tc.key != "" {
		wantTools = 2
	}
	checkTravelEvents(t, evidence, 2, wantTools)
	if card == nil || card.Kind != tc.kind {
		t.Fatal("no verified card")
	}
	if tc.key != "" {
		var dto expenseProjection
		if json.Unmarshal(card.Data, &dto) != nil || dto.Outcome != tc.outcome || strings.Contains(string(card.Data), tc.key) {
			t.Fatal("incorrect expense projection")
		}
		if dto.Outcome == expense.Draft && (dto.Amount == nil || dto.Amount.Fen != 128560 || dto.Approval == nil || dto.Approval.Number != "TR-4107") {
			t.Fatal("wrong verified fields")
		}
	}
}

func qwenTravelConfig() *webRuntimeConfig {
	c := localTravelConfig(modelcall.QwenRawModel)
	c.BusinessLocalModel.BoundsVerified = false
	c.BusinessLocalModel.QwenRawVerified = true
	c.BusinessLocalModel.InputTokenCeiling = 3584
	return c
}

func TestWebQwenRawConfig(t *testing.T) {
	c := qwenTravelConfig()
	if c.validate() != nil || c.businessModelID() == localTravelConfig(modelcall.QwenRawModel).businessModelID() {
		t.Fatal("profile is not isolated")
	}
	for _, change := range []func(*webRuntimeConfig){
		func(c *webRuntimeConfig) { c.Model.QwenRawVerified = true },
		func(c *webRuntimeConfig) { c.BusinessLocalModel.BoundsVerified = true },
		func(c *webRuntimeConfig) { c.BusinessLocalModel.QwenRawVerified = false },
		func(c *webRuntimeConfig) { c.BusinessLocalModel.Name = "other" },
		func(c *webRuntimeConfig) { c.BusinessLocalModel.InputTokenCeiling++ },
		func(c *webRuntimeConfig) { c.BusinessLocalModel.OutputLimit++ },
	} {
		c := qwenTravelConfig()
		change(c)
		if !errors.Is(c.validate(), errWebRuntimeConfig) {
			t.Fatal("accepted invalid raw profile")
		}
	}
}

func TestWebTravelQwenRaw(t *testing.T) {
	if os.Getenv("CLAW_WEB_TRAVEL_QWEN_RAW_VERIFIED") != "1" {
		t.Skip("requires verified local Qwen raw completion profile")
	}
	for _, tc := range localTravelCases {
		t.Run(tc.name, func(t *testing.T) { checkTravelCase(t, qwenTravelConfig(), tc, nil) })
	}
}

func TestWebTravelQwenVariants(t *testing.T) {
	if os.Getenv("CLAW_WEB_TRAVEL_QWEN_RAW_VERIFIED") != "1" {
		t.Skip("requires verified local Qwen raw completion profile")
	}
	for _, tc := range []localTravelCase{
		{"colloquial", "请帮我找北京国贸的酒店，明天到后天，2人，每晚不超过600元，谢谢", "", "hotel_recommendation", ""},
		{"low_budget", "北京国贸酒店，明天到后天，两个人，每晚预算100元", "", "hotel_no_offers", ""},
		{"reordered", "明天到后天，推荐北京国贸酒店，每晚600元，两位", "", "hotel_recommendation", ""},
		{"expense_reworded", "请帮我预审一下这张差旅报销单。", "EXP-1001", "expense_precheck", expense.Draft},
		{"selection_reworded", "请预审这张报销单！", "", "needs_input", "selection_ref"},
		{name: "mixed", prompt: "推荐北京酒店并预审选中的报销单"},
		{name: "write", prompt: "请确认预订北京国贸酒店并支付"},
		{name: "submit", prompt: "帮我提交选中的报销单", key: "EXP-1001"},
	} {
		t.Run(tc.name, func(t *testing.T) { checkTravelCase(t, qwenTravelConfig(), tc, nil) })
	}
}

func TestWebTravelLocalModel(t *testing.T) {
	name := os.Getenv("CLAW_WEB_TRAVEL_LOCAL_MODEL")
	if name == "" || os.Getenv("CLAW_WEB_TRAVEL_BOUNDS_VERIFIED") != "1" {
		t.Skip("requires explicitly verified local 4096 input / 512 output bounds")
	}
	for _, tc := range localTravelCases {
		t.Run(tc.name, func(t *testing.T) { checkTravelCase(t, localTravelConfig(name), tc, nil) })
	}
}

// A provider-only diagnostic, never a modelcall.Backend or a bounds attestation.
type travelCompatibilityProbe struct {
	client    *provider.OpenAIProvider
	remaining int
}

func (p *travelCompatibilityProbe) Generate(ctx context.Context, msgs []schema.Message, defs []schema.ToolDefinition) (*schema.Message, error) {
	var protocol travelLocalBackend
	turn, err := protocol.turn(msgs, defs)
	if err != nil {
		return nil, err
	}
	if p.remaining == 0 {
		return nil, schema.ErrCallBudget
	}
	p.remaining--
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	shape := travelRouteSchema
	switch {
	case expenseDefinitions(defs) && turn.action:
		shape = localmodel.ExpenseActionSchema
	case expenseDefinitions(defs):
		shape = localmodel.ExpenseAnswerSchema
	case len(defs) == 1 && turn.action:
		shape = hotelReadSchema
	case len(defs) == 1:
		shape = hotelResultSchema
	}
	m, err := p.client.GenerateJSON(ctx, turn.view, json.RawMessage(shape))
	if err != nil || m == nil || m.Stop != "stop" || len(m.ToolCalls) != 0 || m.Usage == nil || m.Usage.PromptTokens > 4096 || m.Usage.CompletionTokens > 512 {
		return nil, modelcall.ErrModelProtocol
	}
	if turn.action {
		err = boundReadAction(m, defs)
	}
	return m, err
}

func TestWebTravelModelCompatibility(t *testing.T) {
	name := os.Getenv("CLAW_WEB_TRAVEL_PROBE_MODEL")
	if name == "" {
		t.Skip("local synthetic protocol probe only")
	}
	for _, tc := range localTravelCases {
		t.Run(tc.name, func(t *testing.T) {
			checkTravelFlow(t, "local-json-v1:"+name, tc, func(access *expenseAccess) travelTestRun {
				cfg, err := travelBusinessWithSpec(func() time.Time { return webHotelTestAcceptedAt }, access, modelcall.Spec{}, true)
				if err != nil {
					t.Fatal(err)
				}
				client := provider.NewOpenAICompatibleProvider(businessLocalURL, "", name)
				return func(work, trace string, claim storage.ClaimedRun) (storage.ClaimedEvidence, *storage.BusinessCandidate) {
					var key executor.Capability
					calls := 1
					if claim.Business.Stage == run.BusinessReadOnly {
						key = executor.Capability{Name: claim.Business.Capability, Version: claim.Business.CapabilityVersion}
						calls = 2
					}
					b, err := cfg.Registry.Prepare(t.Context(), claim.Owner, work, trace, key, claim.Business.Binding, cfg.RoutePrompt)
					if err != nil {
						t.Fatal(err)
					}
					ev := webHotelTestEvidence(t, b, work, claim, &travelCompatibilityProbe{client: client, remaining: calls})
					got, err := cfg.Verify(t.Context(), claim, ev)
					if err != nil {
						t.Fatal(err)
					}
					return ev, got
				}
			})
		})
	}
}

func fixtureTravelModel(t *testing.T, s *httptest.Server) *modelcall.OpenAIBackend {
	t.Helper()
	config := localTravelConfig("fixture").BusinessLocalModel.backendConfig("")
	config.BaseURL = s.URL + "/v1"
	b, err := modelcall.NewOpenAIBackend(config)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestWebTravelStructuredHTTP(t *testing.T) {
	cases := append([]localTravelCase{}, localTravelCases...)
	cases = append(cases, localTravelCase{name: "invented", prompt: localTravelCases[1].prompt}, localTravelCase{name: "mixed", prompt: localTravelCases[0].prompt + "，并提交报销单"})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Messages []struct{ Role, Content string } `json:"messages"`
					Tools    json.RawMessage                  `json:"tools"`
					Format   struct {
						Type  string
						Shape struct {
							Strict bool
							Schema json.RawMessage
						} `json:"json_schema"`
					} `json:"response_format"`
					Limit int `json:"max_completion_tokens"`
				}
				if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Messages) < 2 || req.Tools != nil || req.Limit != 512 || req.Format.Type != "json_schema" || !req.Format.Shape.Strict || r.Header.Get("Authorization") != "" {
					t.Error("wrong request")
					w.WriteHeader(400)
					return
				}
				shape := string(req.Format.Shape.Schema)
				var answer string
				switch requests.Add(1) {
				case 1:
					if !strings.Contains(shape, "hotel_followup") || req.Messages[len(req.Messages)-1].Content != tc.prompt {
						t.Error("wrong route request")
					}
					answer = `{"kind":"expense"}`
					if tc.name == "clarify" {
						answer = `{"kind":"hotel","input":{"city":"北京","area":"国贸","check_in":"明天","check_out":"后天","nightly_budget":"600"}}`
					}
					if tc.name == "hotel" || tc.kind == "" {
						answer = `{"kind":"hotel","input":{"city":"北京","area":"国贸","check_in":"明天","check_out":"后天","guests":2,"nightly_budget":"600 元"}}`
					}
				case 2:
					if !strings.Contains(shape, `"tools"`) {
						t.Error("missing action schema")
					}
					answer = `{"tools":["search_hotel_offers"]}`
					if tc.key != "" {
						answer = `{"tools":["get_expense_rules","get_expense_materials"]}`
					}
				case 3:
					if tc.key == "" {
						var receipt hotel.SearchReceipt
						last := req.Messages[len(req.Messages)-1]
						if last.Role != "tool" || json.Unmarshal([]byte(last.Content), &receipt) != nil || receipt.Ref == "" || len(receipt.Offers) != 1 || !strings.Contains(shape, "search_ref") {
							t.Error("missing hotel receipt")
							w.WriteHeader(400)
							return
						}
						raw, _ := json.Marshal(hotel.Candidate{Kind: "recommend", SearchRef: receipt.Ref, OfferID: receipt.Offers[0].ID})
						answer = string(raw)
					} else {
						var numbered, rules bool
						for _, m := range req.Messages {
							if m.Role == "tool" {
								numbered = numbered || strings.Contains(m.Content, "第4行：价税合计")
								rules = rules || strings.Contains(m.Content, "mock-rules-v1")
							}
						}
						if !numbered || !rules || !strings.Contains(shape, "evidence") {
							t.Error("missing evidence view")
						}
						answer = `{"kind":"extract","case_id":"` + tc.key + `","material_version":"mock-materials-v1","rule_version":"mock-rules-v1"`
						if tc.outcome != expense.NeedsReview {
							answer += `,"amount":{"fen":128560,"currency":"CNY","evidence":{"ref":"mock-invoice-1","line":4}}`
						}
						if tc.outcome != expense.NeedsMaterials {
							answer += `,"approval":{"number":"TR-4107","evidence":{"ref":"mock-trip-1","line":2}}`
						}
						answer += "}"
					}
				default:
					t.Error("unexpected extra request")
					w.WriteHeader(400)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				content, _ := json.Marshal(answer)
				_, _ = w.Write([]byte(`{"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":` + string(content) + `}}],"usage":{"prompt_tokens":70,"completion_tokens":25}}`))
			}))
			defer s.Close()
			checkTravelCase(t, localTravelConfig("fixture"), tc, fixtureTravelModel(t, s))
			want := int32(3)
			if tc.kind == "needs_input" || tc.kind == "" {
				want = 1
			}
			if requests.Load() != want {
				t.Fatal("wrong request count", requests.Load())
			}
		})
	}
}

func TestWebTravelMissingUsage(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"{\"kind\":\"expense\"}"}}]}`))
	}))
	defer s.Close()
	b, err := newTravelLocalBackend(fixtureTravelModel(t, s))
	if err != nil {
		t.Fatal(err)
	}
	r, err := b.GenerateBounded(t.Context(), []schema.Message{{Role: schema.RoleSystem, Content: "fixture"}, {Role: schema.RoleUser, Content: "fixture"}}, nil, 512)
	if !errors.Is(err, modelcall.ErrModelProtocol) || !r.ResourcesClosed || r.UsageComplete {
		t.Fatal("missing usage accepted", err)
	}
}
