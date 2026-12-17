package modelcall

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

const openAIStopFixture = `{"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"fixture done"}}],"usage":{"prompt_tokens":0,"completion_tokens":0}}`

func openAIConfigFixture(base string) OpenAIConfig {
	return OpenAIConfig{BaseURL: base + "/v1", APIKey: "synthetic-fixture-only", Model: "synthetic_protocol", BoundsVerified: true, InputTokenCeiling: 5, MaxOutputTokens: 5, MaxRequestBytes: 64 << 10, MaxResponseBytes: 64 << 10, Timeout: 10 * time.Second}
}
func newOpenAIFixture(t *testing.T, config OpenAIConfig) *OpenAIBackend {
	t.Helper()
	b, err := NewOpenAIBackend(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.client.CloseIdleConnections() })
	return b
}
func openAIMessagesFixture() []schema.Message {
	return []schema.Message{{Role: schema.RoleUser, Content: "fixture task"}}
}
func writeOpenAIFixture(w http.ResponseWriter, data string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, data)
}

func TestOpenAISocketRequestCapAndDerivedHistory(t *testing.T) {
	var requests atomic.Int32
	requestC := make(chan openAIRequest, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != "POST" || r.URL.Path != "/v1/chat/completions" || r.ProtoMajor != 1 || !r.Close || r.Header.Get("Authorization") != "Bearer synthetic-fixture-only" {
			t.Error("wrong request protocol/path/auth/connection lifecycle")
		}
		var request openAIRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		requestC <- request
		writeOpenAIFixture(w, openAIStopFixture)
	}))
	defer server.Close()
	b := newOpenAIFixture(t, openAIConfigFixture(server.URL))
	msgs := []schema.Message{
		{Role: schema.RoleSystem, Content: "fixture system"},
		{Role: schema.RoleUser, Content: "fixture task"},
		{Role: schema.RoleAssistant, ToolCalls: []schema.ToolCall{{ID: "call_1", Name: "read_file", Arguments: json.RawMessage(`{"path":"fixture.txt"}`)}}, Usage: &schema.Usage{PromptTokens: 1}},
		{Role: schema.RoleUser, ToolCallID: "call_1", Content: "fixture tool result"},
	}
	tools := []schema.ToolDefinition{{Name: "read_file", Description: "fixture read", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}}}
	if bound, err := b.InputUpperBound(context.Background(), msgs, tools); err != nil || bound != 5 || requests.Load() != 0 {
		t.Fatal("preflight is not local", bound, err)
	}
	g := newGroupFixture(t, 100, 5, fixtureSpec(b), nil)
	msg, err := g.Main().Generate(g.Context(), msgs, tools)
	if err != nil || msg == nil || msg.Usage == nil || *msg.Usage != (schema.Usage{}) {
		t.Fatal("explicit zero lost", msg, err)
	}
	request := <-requestC
	if request.Model != "synthetic_protocol" || request.MaxCompletionTokens != 5 || request.N != 1 || request.Stream || request.Store {
		t.Fatal("output cap/choice/storage flags missing")
	}
	if len(request.Messages) != len(msgs) || request.Messages[3].Role != "tool" || request.Messages[3].ToolCallID != "call_1" || request.Messages[3].Content != msgs[3].Content || request.Messages[2].ToolCalls[0].Function.Arguments != string(msgs[2].ToolCalls[0].Arguments) || len(request.Tools) != 1 {
		t.Fatal("derived tool history altered")
	}
	if requests.Load() != 1 || g.budget.State().ChargedTokens != 0 || g.budget.State().Calls != 1 || g.slots.State().Active != 0 {
		t.Fatal("hidden attempt/refund/closure mismatch")
	}
	body, err := b.requestBody(msgs, tools, 5, false)
	if err != nil || !strings.Contains(string(body), `"stream":false`) || !strings.Contains(string(body), `"store":false`) || strings.Contains(string(body), `"max_tokens"`) || strings.Contains(string(body), `"usage"`) {
		t.Fatal("wire flags or history metadata leakage", err)
	}
	transport := b.client.Transport.(*http.Transport)
	if transport.Proxy != nil || !transport.DisableKeepAlives || !transport.DisableCompression || transport.ForceAttemptHTTP2 || transport.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("unsafe transport configuration")
	}
}

func TestOpenAIConfigurationAndPreflightRejectBeforeNetwork(t *testing.T) {
	base := openAIConfigFixture("http://127.0.0.1:1") // No request is made.
	for name, change := range map[string]func(*OpenAIConfig){
		"unverified":      func(c *OpenAIConfig) { c.BoundsVerified = false },
		"input":           func(c *OpenAIConfig) { c.InputTokenCeiling = 0 },
		"output":          func(c *OpenAIConfig) { c.MaxOutputTokens = 0 },
		"public-http":     func(c *OpenAIConfig) { c.BaseURL = "http://example.invalid/v1" },
		"url-credentials": func(c *OpenAIConfig) { c.BaseURL = "https://user:fixture@example.invalid/v1" },
		"query":           func(c *OpenAIConfig) { c.BaseURL = "https://example.invalid/v1?key=fixture" },
		"header":          func(c *OpenAIConfig) { c.APIKey = "fixture\r\nInjected: header" },
		"request-bytes":   func(c *OpenAIConfig) { c.MaxRequestBytes = 0 },
		"response-bytes":  func(c *OpenAIConfig) { c.MaxResponseBytes = 17 << 20 },
		"timeout":         func(c *OpenAIConfig) { c.Timeout = 2 * time.Minute },
	} {
		t.Run(name, func(t *testing.T) {
			c := base
			change(&c)
			if _, err := NewOpenAIBackend(c); !errors.Is(err, ErrConfig) {
				t.Fatal(err)
			}
		})
	}
	b := newOpenAIFixture(t, base)
	for _, msgs := range [][]schema.Message{
		nil,
		{{Role: "unexpected", Content: "fixture"}},
		{{Role: schema.RoleUser, ToolCalls: []schema.ToolCall{{ID: "call_1"}}}},
		{{Role: schema.RoleAssistant, ToolCalls: []schema.ToolCall{{ID: "call_1", Name: "read_file", Arguments: json.RawMessage(`{"x":1,"x":2}`)}}}},
		make([]schema.Message, 4097),
	} {
		if _, err := b.InputUpperBound(context.Background(), msgs, nil); !errors.Is(err, run.ErrCallBound) {
			t.Fatal(err)
		}
	}
	if _, err := b.InputUpperBound(context.Background(), openAIMessagesFixture(), []schema.ToolDefinition{{Name: "fixture", InputSchema: func() {}}}); !errors.Is(err, run.ErrCallBound) {
		t.Fatal("invalid schema silently accepted", err)
	}
	b.requestBytes = 8
	if _, err := b.InputUpperBound(context.Background(), openAIMessagesFixture(), nil); !errors.Is(err, ErrModelRequestSize) {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := b.InputUpperBound(ctx, openAIMessagesFixture(), nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if r, err := b.GenerateBounded(context.Background(), openAIMessagesFixture(), nil, 6); !errors.Is(err, run.ErrCallBound) || !r.ResourcesClosed {
		t.Fatal("invalid cap reached network", err)
	}
}

func TestOpenAINoRedirectRetryOrUnsafeErrorText(t *testing.T) {
	var targetCalls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetCalls.Add(1)
		writeOpenAIFixture(w, openAIStopFixture)
	}))
	defer target.Close()
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Location", target.URL)
				w.WriteHeader(status)
				_, _ = io.WriteString(w, "fixture-sensitive-body")
			}))
			defer server.Close()
			b := newOpenAIFixture(t, openAIConfigFixture(server.URL))
			g := newGroupFixture(t, 100, 5, fixtureSpec(b), nil)
			_, err := g.Main().Generate(g.Context(), openAIMessagesFixture(), nil)
			var statusErr *HTTPStatusError
			if !errors.As(err, &statusErr) || statusErr.Status != status || strings.Contains(err.Error(), "fixture-sensitive-body") || strings.Contains(err.Error(), server.URL) || strings.Contains(err.Error(), "synthetic-fixture-only") {
				t.Fatal("unsafe or unclassified error", err)
			}
			if calls.Load() != 1 || targetCalls.Load() != 0 || g.budget.State().ChargedTokens != 10 || g.budget.State().Calls != 1 || g.slots.State().Active != 0 {
				t.Fatal("redirect/retry/refund/lease violation")
			}
		})
	}
	t.Run("peer-disconnect", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
		}))
		defer server.Close()
		b := newOpenAIFixture(t, openAIConfigFixture(server.URL))
		r, err := b.GenerateBounded(context.Background(), openAIMessagesFixture(), nil, 5)
		if !errors.Is(err, ErrModelHTTP) || !r.ResourcesClosed || calls.Load() != 1 || strings.Contains(err.Error(), server.URL) {
			t.Fatal("disconnect retried or unsafe error", err)
		}
	})
}

func TestOpenAITLSVerificationAndHTTP1(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.ProtoMajor != 1 {
			t.Error("HTTP/2 enabled")
		}
		writeOpenAIFixture(w, openAIStopFixture)
	}))
	server.EnableHTTP2 = true
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	defer server.Close()
	config := openAIConfigFixture(server.URL)
	untrusted := newOpenAIFixture(t, config)
	if reply, err := untrusted.GenerateBounded(context.Background(), openAIMessagesFixture(), nil, 5); !errors.Is(err, ErrModelHTTP) || !reply.ResourcesClosed || requests.Load() != 0 {
		t.Fatal("untrusted TLS accepted", err)
	}
	config.RootCAs = x509.NewCertPool()
	config.RootCAs.AddCert(server.Certificate())
	trusted := newOpenAIFixture(t, config)
	if reply, err := trusted.GenerateBounded(context.Background(), openAIMessagesFixture(), nil, 5); err != nil || !reply.ResourcesClosed || requests.Load() != 1 {
		t.Fatal("verified TLS/HTTP1 failed", err)
	}
}

// These fixtures exercise the real adapter's close handling, not an actual
// socket Close error. Standard net/http remains the only production transport.
type roundTripFixture func(*http.Request) (*http.Response, error)

func (f roundTripFixture) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type bodyCloseFixture struct {
	io.Reader
	closes           atomic.Int32
	err              error
	started, release chan struct{}
}

func (b *bodyCloseFixture) Close() error {
	b.closes.Add(1)
	if b.started != nil {
		close(b.started)
		<-b.release
	}
	return b.err
}
func installResponseFixture(b *OpenAIBackend, status int, contentType string, body *bodyCloseFixture) {
	b.client.Transport = roundTripFixture(func(r *http.Request) (*http.Response, error) {
		_ = r.Body.Close()
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {contentType}}, Body: body, Request: r}, nil
	})
}

func TestOpenAIClosesSuccessAndEveryResponseFailure(t *testing.T) {
	for _, tc := range []struct {
		name, data, contentType string
		status, limit           int
		want                    error
	}{
		{"success", openAIStopFixture, "application/json", 200, 4096, nil},
		{"status", "fixture-sensitive", "application/json", 500, 4096, ErrModelHTTP},
		{"redirect", "fixture-sensitive", "application/json", 307, 4096, ErrModelHTTP},
		{"oversize", openAIStopFixture, "application/json", 200, 8, ErrModelResponseSize},
		{"invalid-json", "{", "application/json", 200, 4096, ErrModelProtocol},
		{"duplicate", strings.Replace(openAIStopFixture, `"index":0`, `"index":0,"index":0`, 1), "application/json", 200, 4096, ErrModelProtocol},
		{"trailing", openAIStopFixture + `{}`, "application/json", 200, 4096, ErrModelProtocol},
		{"mime", openAIStopFixture, "text/plain", 200, 4096, ErrModelProtocol},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newOpenAIFixture(t, openAIConfigFixture("http://127.0.0.1:1"))
			b.responseBytes = tc.limit
			body := &bodyCloseFixture{Reader: strings.NewReader(tc.data)}
			installResponseFixture(b, tc.status, tc.contentType, body)
			r, err := b.GenerateBounded(context.Background(), openAIMessagesFixture(), nil, 5)
			if (tc.want == nil && err != nil) || (tc.want != nil && !errors.Is(err, tc.want)) || !r.ResourcesClosed || body.closes.Load() != 1 {
				t.Fatal("wrong result or missing Close", err, body.closes.Load())
			}
		})
	}
	b := newOpenAIFixture(t, openAIConfigFixture("http://127.0.0.1:1"))
	body := &bodyCloseFixture{Reader: strings.NewReader(openAIStopFixture), err: errors.New("fixture-sensitive-close-error")}
	installResponseFixture(b, 200, "application/json", body)
	g := newGroupFixture(t, 100, 5, fixtureSpec(b), nil)
	_, err := g.Main().Generate(g.Context(), openAIMessagesFixture(), nil)
	if !errors.Is(err, ErrResourcesUnconfirmed) || strings.Contains(err.Error(), "fixture-sensitive-close-error") || body.closes.Load() != 1 {
		t.Fatal(err)
	}
	if g.budget.State().ChargedTokens != 10 || g.slots.State().Active != 1 {
		t.Fatal("unconfirmed response closure refunded/released")
	}
	if _, err := g.slots.Acquire(context.Background(), "tenant_b"); !errors.Is(err, scheduler.ErrCallSlotsClosed) {
		t.Fatal(err)
	}
	if err := g.Close(); !errors.Is(err, ErrResourcesUnconfirmed) {
		t.Fatal(err)
	}
}

func TestOpenAIHoldsLeaseUntilResponseCloseActuallyReturns(t *testing.T) {
	b := newOpenAIFixture(t, openAIConfigFixture("http://127.0.0.1:1"))
	body := &bodyCloseFixture{Reader: strings.NewReader(openAIStopFixture), started: make(chan struct{}), release: make(chan struct{})}
	installResponseFixture(b, 200, "application/json", body)
	g := newGroupFixture(t, 100, 5, fixtureSpec(b), nil)
	var once sync.Once
	var wg sync.WaitGroup
	release := func() { once.Do(func() { close(body.release) }) }
	t.Cleanup(func() { release(); g.Close(); wg.Wait() })
	result := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := g.Main().Generate(g.Context(), openAIMessagesFixture(), nil)
		result <- err
	}()
	receiveSignal(t, body.started)
	if g.slots.State().Active != 1 {
		t.Fatal("lease released during response Close")
	}
	select {
	case err := <-result:
		t.Fatal("Generate returned during Close", err)
	default:
	}
	release()
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if g.slots.State().Active != 0 || body.closes.Load() != 1 {
		t.Fatal("closed response still leased")
	}
}

func TestOpenAIJoinsAsynchronousRequestBodyClose(t *testing.T) {
	b := newOpenAIFixture(t, openAIConfigFixture("http://127.0.0.1:1"))
	responseClosed, releaseRequest := make(chan struct{}), make(chan struct{})
	responseRelease := make(chan struct{})
	close(responseRelease)
	body := &bodyCloseFixture{Reader: strings.NewReader(openAIStopFixture), started: responseClosed, release: responseRelease}
	var once sync.Once
	var wg sync.WaitGroup
	release := func() { once.Do(func() { close(releaseRequest) }) }
	b.client.Transport = roundTripFixture(func(r *http.Request) (*http.Response, error) {
		if r.GetBody != nil {
			t.Error("replayable request")
		}
		wg.Add(1)
		go func() { defer wg.Done(); <-releaseRequest; _ = r.Body.Close() }()
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: body, Request: r}, nil
	})
	g := newGroupFixture(t, 100, 5, fixtureSpec(b), nil)
	t.Cleanup(func() { release(); g.Close(); wg.Wait() })
	result := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := g.Main().Generate(g.Context(), openAIMessagesFixture(), nil)
		result <- err
	}()
	receiveSignal(t, responseClosed)
	if g.slots.State().Active != 1 {
		t.Fatal("response Close released still-open request")
	}
	select {
	case err := <-result:
		t.Fatal("request Close not joined", err)
	default:
	}
	release()
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if g.slots.State().Active != 0 {
		t.Fatal("closed request still leased")
	}
}

func TestOpenAIOutputLimitAndBackendDeadlineStopSummaryAndMain(t *testing.T) {
	for _, mode := range []string{"length", "backend-deadline", "header-deadline"} {
		t.Run(mode, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if mode != "length" {
					// Consume the request so HTTP/1 can observe peer cancellation.
					_, _ = io.Copy(io.Discard, r.Body)
					_ = r.Body.Close()
					<-r.Context().Done()
					return
				}
				writeOpenAIFixture(w, strings.Replace(openAIStopFixture, `"stop"`, `"length"`, 1))
			}))
			defer server.Close()
			config := openAIConfigFixture(server.URL)
			if mode == "backend-deadline" {
				config.Timeout = 100 * time.Millisecond
			}
			b := newOpenAIFixture(t, config)
			if mode == "header-deadline" {
				// Make the transport report timeout while the call context is still live.
				b.client.Transport.(*http.Transport).ResponseHeaderTimeout = 50 * time.Millisecond
			}
			main := &backendFixture{}
			summary := fixtureSpec(b)
			g := newGroupFixture(t, 100, 5, fixtureSpec(main), &summary)
			want := ErrOutputLimit
			if mode != "length" {
				want = ErrCallTimeout
			}
			_, err := g.Summary().Generate(g.Context(), openAIMessagesFixture(), nil)
			if !errors.Is(err, want) || !errors.Is(g.Err(), want) || !errors.Is(context.Cause(g.Context()), want) {
				t.Fatal("summary hard stop lost", err, g.Err())
			}
			if _, err := g.Main().Generate(g.Context(), openAIMessagesFixture(), nil); err == nil || main.attempts.Load() != 0 {
				t.Fatal("main bypassed summary hard stop", err)
			}
			if requests.Load() != 1 || g.budget.State().ChargedTokens != 10 || g.slots.State().Active != 0 {
				t.Fatal("hard failure refunded/retried/leaked")
			}
		})
	}
}

func TestOpenAIReplyUsageAndStrictFinishEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, usage string
		complete    bool
		want        error
	}{
		{"zero", `{"prompt_tokens":0,"completion_tokens":0}`, true, nil},
		{"absent", `null`, false, nil},
		{"partial", `{"prompt_tokens":1}`, false, nil},
		{"null-field", `{"prompt_tokens":null,"completion_tokens":0}`, false, nil},
		{"overflow", `{"prompt_tokens":92233720368547758080,"completion_tokens":0}`, false, run.ErrCallUsage},
		{"fraction", `{"prompt_tokens":1.5,"completion_tokens":0}`, false, run.ErrCallUsage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := strings.Replace(openAIStopFixture, `{"prompt_tokens":0,"completion_tokens":0}`, tc.usage, 1)
			msg, complete, err := decodeOpenAIReply([]byte(data))
			if tc.name == "partial" && (msg == nil || msg.Observed == nil || msg.Observed.Input == nil || *msg.Observed.Input != 1 || msg.Observed.Output != nil || msg.Stop != "stop") {
				t.Fatal("missing partial evidence", msg)
			}
			if msg == nil || complete != tc.complete || (tc.want == nil && err != nil) || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatal(msg, complete, err)
			}
		})
	}
	for _, data := range []string{
		strings.Replace(openAIStopFixture, `"stop"`, `"unexpected"`, 1),
		strings.Replace(openAIStopFixture, `"stop"`, `"content_filter"`, 1),
		strings.Replace(openAIStopFixture, `"role":"assistant"`, `"role":"user"`, 1),
		strings.Replace(openAIStopFixture, `"prompt_tokens":0`, `"prompt_tokens":0,"prompt_tokens":1`, 1),
		strings.Replace(openAIStopFixture, `"prompt_tokens":0`, `"prompt_tokens":1,"prompt_tokens":0`, 1),
		strings.Replace(openAIStopFixture, `"prompt_tokens":0`, `"prompt_tokens":1,"Prompt_Tokens":0`, 1),
		strings.Replace(openAIStopFixture, `"usage":`, `"Usage":`, 1),
		`{"x":` + strings.Repeat(`{"x":`, 70) + `0` + strings.Repeat(`}`, 71),
		openAIStopFixture + ` true`,
	} {
		if _, _, err := decodeOpenAIReply([]byte(data)); !errors.Is(err, ErrModelProtocol) {
			t.Fatal("ambiguous reply accepted", err)
		}
	}
	for _, refused := range []string{strings.Replace(openAIStopFixture, `"stop"`, `"content_filter"`, 1), strings.Replace(openAIStopFixture, `"role":"assistant"`, `"role":"assistant","refusal":"private"`, 1)} {
		if m, _, err := decodeOpenAIReply([]byte(refused)); m != nil || !errors.Is(err, schema.ErrRefusal) || !errors.Is(err, ErrModelProtocol) {
			t.Fatal("missing refusal", err)
		}
	}
	toolReply := `{"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"fixture.txt\"}"}}]}}]}`
	if msg, complete, err := decodeOpenAIReply([]byte(toolReply)); err != nil || complete || msg == nil || len(msg.ToolCalls) != 1 || string(msg.ToolCalls[0].Arguments) != `{"path":"fixture.txt"}` {
		t.Fatal(msg, complete, err)
	}
	truncated := strings.Replace(strings.Replace(toolReply, `"tool_calls","message"`, `"length","message"`, 1), `fixture.txt`, `fixture`, 1)
	// Keep the outer protocol valid but truncate the inner argument JSON.
	truncated = strings.Replace(truncated, `\"fixture\"}`, `\"fixture`, 1)
	if _, _, err := decodeOpenAIReply([]byte(truncated)); !errors.Is(err, ErrOutputLimit) {
		t.Fatal("truncated arguments lost output gate", err)
	}
	for _, usage := range []string{`{"prompt_tokens":-1,"completion_tokens":0}`, `{"prompt_tokens":6,"completion_tokens":0}`, `{"prompt_tokens":0,"completion_tokens":6}`} {
		b := newOpenAIFixture(t, openAIConfigFixture("http://127.0.0.1:1"))
		body := &bodyCloseFixture{Reader: strings.NewReader(strings.Replace(openAIStopFixture, `{"prompt_tokens":0,"completion_tokens":0}`, usage, 1))}
		installResponseFixture(b, 200, "application/json", body)
		g := newGroupFixture(t, 100, 5, fixtureSpec(b), nil)
		if _, err := g.Main().Generate(g.Context(), openAIMessagesFixture(), nil); !errors.Is(err, run.ErrCallUsage) || g.Context().Err() == nil || !g.budget.State().Blocked || g.budget.State().ChargedTokens != 10 {
			t.Fatal("bad usage not latched", err)
		}
	}
}
