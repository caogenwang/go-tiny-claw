package modelcall

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/provider"
)

const textChunk = `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"甲","reasoning_content":"ignored"}}]}` + "\r\n\r\n"
const stopChunk = `data: {"choices":[{"index":0,"delta":{"content":"乙"},"finish_reason":"stop"}]}` + "\n\n"
const endChunk = "data: [DONE]\n\n"

func TestBoundedActionStream(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req openAIRequest
		if json.NewDecoder(r.Body).Decode(&req) != nil || !req.Stream || req.StreamOptions == nil || !req.StreamOptions.IncludeUsage || req.MaxCompletionTokens != 5 || req.Store || req.N != 1 {
			t.Error("unbounded or incomplete stream request")
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		io.WriteString(w, textChunk+stopChunk+`data: {"choices":[],"usage":{"prompt_tokens":2,"completion_tokens":1}}`+"\n\n"+endChunk)
	}))
	defer server.Close()
	backend := newOpenAIFixture(t, openAIConfigFixture(server.URL))
	spec := fixtureSpec(backend)
	g := newGroupFixture(t, 10, 1, spec, &spec)
	defer g.Close()
	if _, ok := g.Summary().(provider.StreamingProvider); ok {
		t.Fatal("streaming summary")
	}
	stream := g.Main().(provider.StreamingProvider)
	var parts []string
	m, err := stream.GenerateStream(context.Background(), openAIMessagesFixture(), nil, func(s string) { parts = append(parts, s) })
	if err != nil || m.Content != "甲乙" || strings.Join(parts, "/") != "甲/乙" || m.Usage == nil || m.Usage.PromptTokens != 2 || m.Usage.CompletionTokens != 1 {
		t.Fatal("wrong text or usage", err)
	}
	if _, err = g.Summary().Generate(context.Background(), openAIMessagesFixture(), nil); !errors.Is(err, run.ErrCallBudget) || calls.Load() != 1 {
		t.Fatal("stream bypassed shared budget")
	}
}

func TestActionStreamRejectsIncompleteOrAmbiguousResponses(t *testing.T) {
	good := textChunk + stopChunk + endChunk
	for _, tc := range []struct {
		name, data string
		limit      int
		want       error
	}{
		{"missing finish", textChunk + endChunk, 4096, ErrModelProtocol},
		{"missing done", textChunk + stopChunk, 4096, ErrModelProtocol},
		{"after done", good + textChunk, 4096, ErrModelProtocol},
		{"after finish", textChunk + stopChunk + stopChunk + endChunk, 4096, ErrModelProtocol},
		{"wrong choice", strings.Replace(good, `"index":0`, `"index":1`, 1), 4096, ErrModelProtocol},
		{"duplicate", strings.Replace(good, `"index":0`, `"index":0,"index":0`, 1), 4096, ErrModelProtocol},
		{"role", strings.Replace(good, "assistant", "user", 1), 4096, ErrModelProtocol},
		{"size", good, len(good) - 1, ErrModelResponseSize},
		{"length", strings.Replace(good, "stop", "length", 1), 4096, ErrOutputLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, complete, err := decodeOpenAIStream(strings.NewReader(tc.data), tc.limit, func(string) {})
			if m != nil || complete || !errors.Is(err, tc.want) {
				t.Fatal("unexpected result", err)
			}
		})
	}
}

func TestCancelBoundedActionStream(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, textChunk)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-ctx.Done():
		}
	}))
	defer server.Close()
	b := newOpenAIFixture(t, openAIConfigFixture(server.URL))
	reply, err := b.GenerateStreamBounded(ctx, openAIMessagesFixture(), nil, 5, func(string) { cancel() })
	if !errors.Is(err, context.Canceled) || reply.Message != nil || reply.UsageComplete || !reply.ResourcesClosed {
		t.Fatal("canceled stream did not close cleanly", err)
	}
}
