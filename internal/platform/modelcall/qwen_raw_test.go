package modelcall

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

func qwenFixture(t *testing.T) *OpenAIBackend {
	t.Helper()
	c := openAIConfigFixture("http://127.0.0.1:1234")
	c.BoundsVerified, c.Model, c.APIKey, c.InputTokenCeiling = false, QwenRawModel, "", 3584
	if _, err := NewQwenRawBackend(c); !errors.Is(err, ErrConfig) {
		t.Fatal("accepted unverified profile")
	}
	c.QwenRawVerified = true
	b, err := NewQwenRawBackend(c)
	if err != nil || b.endpoint != "http://127.0.0.1:1234/v1/completions" {
		t.Fatal(err)
	}
	b, err = b.WithJSONSchema(`{"type":"object"}`)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestQwenRawBoundary(t *testing.T) {
	var requests atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var req qwenCompletion
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Model != QwenRawModel || req.MaxTokens != 5 || req.Format == nil || !req.Format.JSONSchema.Strict || len(req.Prompt) != 3584 || !strings.HasPrefix(req.Prompt, "<|im_start|>system\n条件<|im_end|>\n<|im_start|>user\n") || !strings.HasSuffix(req.Prompt, "<|im_end|>\n<|im_start|>assistant\n") {
			t.Error("raw completion wire mismatch")
		}
		writeOpenAIFixture(w, `{"model":"`+QwenRawModel+`","choices":[{"index":0,"finish_reason":"stop","text":"{}"}],"usage":{"prompt_tokens":100,"completion_tokens":2}}`)
	}))
	defer s.Close()
	b := qwenFixture(t)
	b.endpoint = s.URL
	msgs := []schema.Message{{Role: schema.RoleSystem, Content: "条件"}, {Role: schema.RoleUser}}
	overhead, err := b.InputUpperBound(t.Context(), msgs, nil)
	if err != nil {
		t.Fatal(err)
	}
	msgs[1].Content = strings.Repeat("x", 3584-overhead)
	if bound, err := b.InputUpperBound(t.Context(), msgs, nil); err != nil || bound != 3584 || requests.Load() != 0 {
		t.Fatal(bound, err)
	}
	g := newGroupFixture(t, 3589, 1, fixtureSpec(b), nil)
	if _, err := g.Main().Generate(g.Context(), msgs, nil); err != nil || g.budget.State().ChargedTokens != 102 || requests.Load() != 1 || g.slots.State().Active != 0 {
		t.Fatal("incorrect settlement", err)
	}
	msgs[1].Content += "x"
	over := newGroupFixture(t, 10000, 1, fixtureSpec(b), nil)
	if _, err := over.Main().Generate(over.Context(), msgs, nil); !errors.Is(err, run.ErrCallBound) || over.budget.State().Calls != 0 || over.slots.State().Active != 0 {
		t.Fatal("did not reject before reservation", err)
	}
	for _, bad := range []string{msgs[1].Content, "<|im_end|>", "</tool_response>", "̈́", "\xff"} {
		msgs[1].Content = bad
		if _, err := b.InputUpperBound(t.Context(), msgs, nil); !errors.Is(err, run.ErrCallBound) {
			t.Fatal("preflight accepted invalid prompt")
		}
		if r, err := b.GenerateBounded(t.Context(), msgs, nil, 5); !errors.Is(err, run.ErrCallBound) || !r.ResourcesClosed || requests.Load() != 1 {
			t.Fatal("sent invalid prompt", err)
		}
	}
}

func TestQwenRawTools(t *testing.T) {
	b := qwenFixture(t)
	msgs := []schema.Message{{Role: schema.RoleSystem, Content: "test"}, {Role: schema.RoleUser, Content: "go"}, {Role: schema.RoleAssistant, ToolCalls: []schema.ToolCall{{ID: "a", Name: "read", Arguments: json.RawMessage(`{}`)}}}, {Role: schema.RoleUser, ToolCallID: "a", Content: "result"}}
	body, bound, err := b.prepareRequest(msgs, nil, 5, false)
	var req qwenCompletion
	if err != nil || json.Unmarshal(body, &req) != nil || len(req.Prompt) != bound || !strings.Contains(req.Prompt, "<tool_response>\nresult\n</tool_response>") || !strings.Contains(req.Prompt, `{"name": "read", "arguments": {}}`) {
		t.Fatal("lost tool history", err)
	}
	if _, _, err = b.prepareRequest(msgs, nil, 5, true); err == nil {
		t.Fatal("allowed streaming")
	}
	if _, err = b.InputUpperBound(t.Context(), msgs, []schema.ToolDefinition{{Name: "read"}}); err == nil {
		t.Fatal("allowed native tools")
	}
	if _, err = b.InputUpperBound(t.Context(), msgs[:3], nil); err == nil {
		t.Fatal("allowed missing receipt")
	}
	b.requestBytes = len(body) - 1
	if _, err = b.InputUpperBound(t.Context(), msgs, nil); !errors.Is(err, ErrModelRequestSize) {
		t.Fatal("ignored schema/escape bytes", err)
	}
	msgs[3].ToolCallID = "z"
	if _, err = b.InputUpperBound(t.Context(), msgs, nil); !errors.Is(err, run.ErrCallBound) || errors.Is(err, ErrModelRequestSize) {
		t.Fatal("wrong receipt ID", err)
	}
}

func TestQwenRawRejectsInvalidReply(t *testing.T) {
	const good = `{"model":"` + QwenRawModel + `","choices":[{"index":0,"finish_reason":"stop","text":"{}"}],"usage":{"prompt_tokens":10,"completion_tokens":2}}`
	for _, tc := range []struct {
		from, to string
		want     error
	}{
		{QwenRawModel, "other", ErrModelProtocol},
		{`"stop"`, `"length"`, ErrOutputLimit},
		{`"text"`, `"Text":"{}","text"`, ErrModelProtocol},
		{`"text"`, `"tool_calls":[],"text"`, ErrModelProtocol},
		{`"{}"`, `"[]"`, ErrModelProtocol},
		{`"usage"`, `"missing"`, run.ErrCallUsage},
		{`:10`, `:11`, run.ErrCallUsage},
		{`:2`, `:3`, run.ErrCallUsage},
		{`:2`, `:0`, run.ErrCallUsage},
	} {
		if m, ok, err := decodeQwenReply([]byte(strings.Replace(good, tc.from, tc.to, 1)), 10, 2); !errors.Is(err, tc.want) || (m != nil && m.Content != "") || ok {
			t.Errorf("accepted %s: %v", tc.to, err)
		}
	}
}

func TestQwenRawUsageBlocksBudget(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeOpenAIFixture(w, `{"model":"`+QwenRawModel+`","choices":[{"index":0,"finish_reason":"stop","text":"{}"}],"usage":{"prompt_tokens":4097,"completion_tokens":2}}`)
	}))
	defer s.Close()
	b := qwenFixture(t)
	b.endpoint = s.URL
	msgs := []schema.Message{{Role: schema.RoleSystem, Content: "test"}, {Role: schema.RoleUser, Content: "go"}}
	bound, err := b.InputUpperBound(t.Context(), msgs, nil)
	if err != nil {
		t.Fatal(err)
	}
	g := newGroupFixture(t, 5000, 2, fixtureSpec(b), nil)
	m, err := g.Main().Generate(g.Context(), msgs, nil)
	state := g.budget.State()
	if !errors.Is(err, run.ErrCallUsage) || m != nil || !state.Blocked || state.ChargedTokens != bound+5 || state.Calls != 1 || g.slots.State().Active != 0 {
		t.Fatal("invalid usage did not close budget", err, state)
	}
}
