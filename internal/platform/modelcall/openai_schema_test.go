package modelcall

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

func TestOpenAIJSONSchemaPreflight(t *testing.T) {
	base := newOpenAIFixture(t, openAIConfigFixture("http://127.0.0.1:1"))
	msgs := openAIMessagesFixture()
	plain, err := base.requestBody(msgs, nil, 5, false)
	if err != nil || strings.Contains(string(plain), "response_format") {
		t.Fatal("ordinary chat changed", err)
	}
	if _, err := base.WithJSONSchema(`{"type":"object","type":"array"}`); !errors.Is(err, ErrConfig) {
		t.Fatal("ambiguous schema", err)
	}
	base.requestBytes = len(plain)
	b, err := base.WithJSONSchema(`{"type":"object"}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = b.InputUpperBound(t.Context(), msgs, nil); !errors.Is(err, ErrModelRequestSize) {
		t.Fatal("schema not counted", err)
	}
	if _, err = base.InputUpperBound(t.Context(), msgs, nil); err != nil {
		t.Fatal("mutated shared backend", err)
	}
	if _, err = b.InputUpperBound(t.Context(), msgs, []schema.ToolDefinition{{Name: "read"}}); !errors.Is(err, run.ErrCallBound) {
		t.Fatal(err)
	}
	if _, err = b.requestBody(msgs, nil, 5, true); !errors.Is(err, run.ErrCallBound) {
		t.Fatal(err)
	}
}

func TestOpenAIJSONSchemaSettlement(t *testing.T) {
	for _, tc := range []struct {
		name, choice string
		want         error
	}{
		{"success", `{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"{}"}}`, nil},
		{"duplicate", `{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"{\"x\":1,\"x\":2}"}}`, ErrModelProtocol},
		{"native", `{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"type":"function","id":"c1","function":{"name":"read","arguments":"{}"}}]}}`, ErrModelProtocol},
		{"limit", `{"index":0,"finish_reason":"length","message":{"role":"assistant","content":"{"}}`, ErrOutputLimit},
		{"refusal", `{"index":0,"finish_reason":"stop","message":{"role":"assistant","refusal":"no"}}`, schema.ErrRefusal},
		{"timeout", "", ErrCallTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				var req openAIRequest
				if json.NewDecoder(r.Body).Decode(&req) != nil || req.ResponseFormat == nil || req.ResponseFormat.Type != "json_schema" || !req.ResponseFormat.JSONSchema.Strict || string(req.ResponseFormat.JSONSchema.Schema) != `{"type":"object"}` || len(req.Tools) != 0 || req.Stream || req.Store || req.MaxCompletionTokens != 5 {
					t.Error("wrong structured wire format")
				}
				if tc.choice == "" {
					select {
					case <-r.Context().Done():
					case <-time.After(2 * time.Second):
					}
					return
				}
				writeOpenAIFixture(w, `{"choices":[`+tc.choice+`],"usage":{"prompt_tokens":3,"completion_tokens":2}}`)
			}))
			defer s.Close()
			b, err := newOpenAIFixture(t, openAIConfigFixture(s.URL)).WithJSONSchema(`{"type":"object"}`)
			if err != nil {
				t.Fatal(err)
			}
			spec := fixtureSpec(b)
			if tc.choice == "" {
				spec.Timeout = 300 * time.Millisecond
			}
			g := newGroupFixture(t, 10, 1, spec, nil)
			msg, err := g.Main().Generate(g.Context(), openAIMessagesFixture(), nil)
			if !errors.Is(err, tc.want) || (msg != nil) != (tc.want == nil) {
				t.Fatal("wrong outcome", err)
			}
			cost := 10
			if tc.want == nil {
				cost = 5
			}
			if state := g.budget.State(); state.ChargedTokens != cost || state.Calls != 1 || requests.Load() != 1 || g.slots.State().Active != 0 {
				t.Fatal("incorrect usage, retry or lease", state, requests.Load())
			}
		})
	}
}
