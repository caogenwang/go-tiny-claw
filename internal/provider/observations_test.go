package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

func modelFixture(t *testing.T, body string, stream bool) string {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if stream {
			var request struct {
				Options struct {
					IncludeUsage bool `json:"include_usage"`
				} `json:"stream_options"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || !request.Options.IncludeUsage {
				t.Errorf("stream usage not requested: %v", err)
			}
			w.Header().Set("Content-Type", "text/event-stream")
		} else {
			w.Header().Set("Content-Type", "application/json")
		}
		io.WriteString(w, body)
	}))
	t.Cleanup(s.Close)
	return s.URL
}

func TestOpenAIJSONWireFormat(t *testing.T) {
	for _, structured := range []bool{false, true} {
		t.Run(fmt.Sprintf("schema=%t", structured), func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					return
				}
				if request["tools"] != nil || request["tool_choice"] != nil {
					t.Error("unexpected tools")
				}
				if structured {
					var format struct {
						Type       string `json:"type"`
						JSONSchema struct {
							Name   string         `json:"name"`
							Strict bool           `json:"strict"`
							Schema map[string]any `json:"schema"`
						} `json:"json_schema"`
					}
					if json.Unmarshal(request["response_format"], &format) != nil || format.Type != "json_schema" || !format.JSONSchema.Strict || format.JSONSchema.Name != "answer" || format.JSONSchema.Schema["type"] != "object" {
						t.Error("expected strict JSON schema")
					}
				} else if request["response_format"] != nil {
					t.Error("ordinary request has response_format")
				}
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"choices":[{"message":{"content":"{}"},"finish_reason":"stop"}]}`)
			}))
			defer s.Close()
			p := NewOpenAICompatibleProvider(s.URL, "test", "test")
			var m *schema.Message
			var err error
			if structured {
				m, err = p.GenerateJSON(t.Context(), nil, json.RawMessage(`{"type":"object"}`))
			} else {
				m, err = p.Generate(t.Context(), nil, nil)
			}
			if err != nil || m == nil || m.Content != "{}" || m.Stop != "stop" {
				t.Fatal("bad reply", err)
			}
		})
	}
}

func TestOpenAIObservations(t *testing.T) {
	const call = `"tool_calls":[{"type":"function","id":"c","function":{"name":"read_file","arguments":"{}"}}]`
	for _, tc := range []struct{ reason, refusal, stop string }{
		{"tool_calls", "", "tool_calls"}, {"length", "", "output_limit"},
		{"content_filter", "", "refusal"}, {"stop", "withheld", "refusal"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			body := fmt.Sprintf(`{"model":"ignored","choices":[{"message":{"refusal":%q,%s},"finish_reason":%q}],"usage":{"prompt_tokens":0,"completion_tokens":0,"prompt_tokens_details":{"cached_tokens":0}}}`, tc.refusal, call, tc.reason)
			p := NewOpenAICompatibleProvider(modelFixture(t, body, false), "test", "configured")
			m, err := p.Generate(context.Background(), nil, nil)
			if err != nil || m.Stop != tc.stop || (len(m.ToolCalls) != 0) != (tc.stop == "tool_calls") {
				t.Fatalf("choice: %+v, %v", m, err)
			}
			if m.Usage == nil || *m.Usage != (schema.Usage{}) || m.CachedInput == nil || *m.CachedInput != 0 {
				t.Fatalf("zero usage lost: %+v", m)
			}
			if kind, model := p.MetricIdentity(); kind != "openai-compatible" || model != "configured" {
				t.Fatalf("identity: %q %q", kind, model)
			}
		})
	}
	p := NewOpenAICompatibleProvider(modelFixture(t, `{"choices":[{"message":{"content":"refusal"},"finish_reason":"stop"}]}`, false), "test", "test")
	m, err := p.Generate(context.Background(), nil, nil)
	if err != nil || m.Usage != nil || m.Observed != nil || m.Stop != "stop" || m.Content != "refusal" {
		t.Fatalf("missing usage and ordinary text: %+v, %v", m, err)
	}
}

func TestOpenAIStreamObservations(t *testing.T) {
	const initial = `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c","function":{"name":"read_file","arguments":"{"}}]}}],"usage":null}` + "\n\n"
	const usage = `data: {"choices":[],"usage":{"prompt_tokens":0,"completion_tokens":7}}` + "\n\ndata: [DONE]\n\n"
	for _, tc := range []struct{ reason, refusal, stop string }{
		{"tool_calls", "", "tool_calls"}, {"length", "", "output_limit"}, {"stop", "no", "refusal"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			body := initial + fmt.Sprintf(`data: {"choices":[{"delta":{"refusal":%q,"tool_calls":[{"index":0,"function":{"arguments":"}"}}]},"finish_reason":%q}]}`, tc.refusal, tc.reason) + "\n\n" + usage
			p := NewOpenAICompatibleProvider(modelFixture(t, body, true), "test", "test")
			m, err := p.GenerateStream(context.Background(), nil, nil, nil)
			if err != nil || m.Stop != tc.stop || m.Usage == nil || *m.Usage != (schema.Usage{CompletionTokens: 7}) {
				t.Fatalf("stream: %+v, %v", m, err)
			}
			if tc.stop == "tool_calls" {
				if len(m.ToolCalls) != 1 || string(m.ToolCalls[0].Arguments) != "{}" {
					t.Fatalf("fragments: %+v", m)
				}
			} else if len(m.ToolCalls) != 0 {
				t.Fatalf("unexpected tools: %+v", m)
			}
		})
	}
	p := NewOpenAICompatibleProvider(modelFixture(t, initial, true), "test", "test")
	m, err := p.GenerateStream(context.Background(), nil, nil, nil)
	if err == nil || len(m.ToolCalls) != 0 || m.Usage != nil {
		t.Fatalf("early EOF: %+v, %v", m, err)
	}

	body := `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":null,"completion_tokens":0}}` + "\n\ndata: [DONE]\n\n"
	p = NewOpenAICompatibleProvider(modelFixture(t, body, true), "test", "test")
	var text string
	m, err = p.GenerateStream(context.Background(), nil, nil, func(s string) { text += s })
	if err != nil || m.Stop != "stop" || text != "ok" || m.Content != text || m.Usage != nil || m.Observed == nil || m.Observed.Input != nil || m.Observed.Output == nil || *m.Observed.Output != 0 {
		t.Fatalf("partial usage: %+v, %v", m, err)
	}
}

func TestClaudeObservations(t *testing.T) {
	for _, tc := range []struct{ reason, stop string }{
		{"tool_use", "tool_calls"}, {"refusal", "refusal"}, {"max_tokens", "output_limit"}, {"model_context_window_exceeded", "output_limit"}, {"end_turn", "stop"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			block := `{"type":"tool_use","id":"c","name":"read_file","input":{}}`
			if tc.stop == "stop" {
				block = `{"type":"text","text":"ok"}`
			}
			body := fmt.Sprintf(`{"type":"message","role":"assistant","content":[%s],"stop_reason":%q,"usage":{"input_tokens":0,"cache_read_input_tokens":2,"cache_creation_input_tokens":0}}`, block, tc.reason)
			p := &ClaudeProvider{client: anthropic.NewClient(option.WithAPIKey("test"), option.WithBaseURL(modelFixture(t, body, false))), model: "configured"}
			m, err := p.Generate(context.Background(), nil, nil)
			if err != nil || m.Stop != tc.stop || (len(m.ToolCalls) != 0) != (tc.stop == "tool_calls") {
				t.Fatalf("choice: %+v, %v", m, err)
			}
			if m.Usage != nil || m.Observed == nil || m.Observed.Input == nil || *m.Observed.Input != 0 || m.Observed.Output != nil || m.CachedInput == nil || *m.CachedInput != 2 || m.CacheWrite == nil || *m.CacheWrite != 0 {
				t.Fatalf("usage: %+v", m)
			}
			if kind, model := p.MetricIdentity(); kind != "anthropic-compatible" || model != "configured" {
				t.Fatalf("identity: %q %q", kind, model)
			}
		})
	}
}
