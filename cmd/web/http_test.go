package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func assertAPIError(t *testing.T, rec *httptest.ResponseRecorder, status int) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status=%d want=%d body=%s", rec.Code, status, rec.Body.String())
	}
	var envelope map[string]map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	fields := envelope["error"]
	if len(envelope) != 1 || len(fields) != 3 || fields["code"] == "" || fields["message"] == "" || fields["request_id"] == "" {
		t.Fatalf("unsafe error DTO: %s", rec.Body.String())
	}
	if rec.Header().Get("X-Request-ID") != fields["request_id"] {
		t.Fatal("request ID header mismatch")
	}
}

func TestLegacyHTTPMethods(t *testing.T) {
	for _, route := range []struct{ path, allow, wrong string }{
		{"/", "GET", "POST"}, {"/api/message", "POST", "GET"},
		{"/api/cancel", "POST", "GET"}, {"/api/session", "GET", "POST"},
		{"/api/stream", "GET", "POST"},
	} {
		t.Run(route.path, func(t *testing.T) {
			c := newTestChat(t)
			rec := httptest.NewRecorder()
			newWebMux(c).ServeHTTP(rec, httptest.NewRequest(route.wrong, route.path, nil))
			assertAPIError(t, rec, http.StatusMethodNotAllowed)
			if rec.Header().Get("Allow") != route.allow || c.inbox.HasPending() {
				t.Fatal("wrong method had side effects or missing Allow")
			}
		})
	}
}

func TestMessageStrictBody(t *testing.T) {
	for _, tc := range []struct {
		name, body, contentType, encoding string
		status                            int
		chunked                           bool
	}{
		{"valid", `{"text":"你好"}`, "application/json", "", 200, false},
		{"max-runes", `{"text":"` + strings.Repeat("中", maxPromptRunes) + `"}`, "application/json", "", 200, false},
		{"unknown", `{"text":"ok","workdir":"FORBIDDEN_SENTINEL"}`, "application/json", "", 400, false},
		{"duplicate", `{"text":"ok","text":"bad"}`, "application/json", "", 400, false},
		{"escaped-duplicate", `{"text":"ok","te` + string(rune(92)) + `u0078t":"bad"}`, "application/json", "", 400, false},
		{"case-alias", `{"text":"ok","Text":"bad"}`, "application/json", "", 400, false},
		{"trailing", `{"text":"ok"}{}`, "application/json", "", 400, false},
		{"null", `null`, "application/json", "", 400, false},
		{"array", `[]`, "application/json", "", 400, false},
		{"blank", "{\"text\":\"　\\t\\n\"}", "application/json", "", 400, false},
		{"invalid-utf8", "{\"text\":\"\xff\"}", "application/json", "", 400, false},
		{"too-many-runes", `{"text":"` + strings.Repeat("中", maxPromptRunes+1) + `"}`, "application/json", "", 400, false},
		{"missing-type", `{"text":"ok"}`, "", "", 415, false},
		{"wrong-type", `{"text":"ok"}`, "text/plain", "", 415, false},
		{"wrong-charset", `{"text":"ok"}`, "application/json; charset=latin1", "", 415, false},
		{"gzip", `{"text":"ok"}`, "application/json", "gzip", 415, false},
		{"too-large", strings.Repeat("x", maxRequestBytes+1), "application/json", "", 413, false},
		{"chunked-too-large", strings.Repeat("x", maxRequestBytes+1), "application/json", "", 413, true},
		{"byte-boundary", `{"text":"ok"}` + strings.Repeat(" ", maxRequestBytes-len(`{"text":"ok"}`)), "application/json", "", 200, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestChat(t)
			c.running = true // test acceptance without starting the engine
			req := httptest.NewRequest("POST", "/api/message", strings.NewReader(tc.body))
			if tc.chunked {
				req.ContentLength = -1
			}
			if tc.contentType != "" {
				req.Header.Set("Content-Type", tc.contentType)
			}
			if tc.encoding != "" {
				req.Header.Set("Content-Encoding", tc.encoding)
			}
			rec := httptest.NewRecorder()
			c.handleMessage(rec, req)
			if tc.status == 200 {
				if rec.Code != 200 || !c.inbox.HasPending() {
					t.Fatalf("acceptance failed: %s", rec.Body.String())
				}
			} else {
				assertAPIError(t, rec, tc.status)
				if c.inbox.HasPending() {
					t.Fatal("invalid body was accepted")
				}
			}
		})
	}
}

func TestCancelBodiesAndDuplicateQuery(t *testing.T) {
	for _, body := range []string{"", "{}", "null", `{"text":"bad"}`, "{}{}", "[]"} {
		t.Run(body, func(t *testing.T) {
			c := newTestChat(t)
			req := httptest.NewRequest("POST", "/api/cancel", strings.NewReader(body))
			req.ContentLength = -1 // chunked empty body is valid too
			if body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			c.handleCancel(rec, req)
			if body == "" || body == "{}" {
				if rec.Code != 200 {
					t.Fatalf("cancel: %s", rec.Body.String())
				}
			} else {
				assertAPIError(t, rec, 400)
			}
		})
	}
	c := newTestChat(t)
	rec := httptest.NewRecorder()
	c.handleSession(rec, httptest.NewRequest("GET", "/api/session?a=1&a=2", nil))
	assertAPIError(t, rec, 400)
}

func TestMessageBackpressureAndStoppingErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{{"full", 429}, {"cancel", 409}, {"stopping", 503}} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestChat(t)
			c.running = true
			switch tc.name {
			case "full":
				c.pending = maxLegacyPending
			case "cancel":
				c.cancelRequested = true
			case "stopping":
				c.stopping = true
			}
			req := httptest.NewRequest("POST", "/api/message", strings.NewReader(`{"text":"no side effects"}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			c.handleMessage(rec, req)
			assertAPIError(t, rec, tc.status)
			if c.inbox.HasPending() {
				t.Fatal("rejected input was queued")
			}
			if tc.status != 409 && rec.Header().Get("Retry-After") != "1" {
				t.Fatal("missing Retry-After")
			}
		})
	}
}

func TestHistoryMissingVersusReadFailure(t *testing.T) {
	c := newTestChat(t)
	rec := httptest.NewRecorder()
	c.handleSession(rec, httptest.NewRequest("GET", "/api/session", nil))
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("new history: %s", rec.Body.String())
	}
	if err := os.MkdirAll(filepath.Dir(c.sessionPath()), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.sessionPath(), []byte("FORBIDDEN_SENTINEL\n"), 0600); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	c.handleSession(rec, httptest.NewRequest("GET", "/api/session", nil))
	assertAPIError(t, rec, 500)
	if strings.Contains(rec.Body.String(), c.workDir) || strings.Contains(rec.Body.String(), "FORBIDDEN_SENTINEL") {
		t.Fatal("internal read error leaked")
	}
	if got := errString(errors.New("FORBIDDEN_SENTINEL /private/provider")); strings.Contains(got, "FORBIDDEN_SENTINEL") {
		t.Fatal("run error leaked")
	}
}

type deadlineWriter struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
	writeErr  error
	flushErr  error
	onFlush   func()
}

func (w *deadlineWriter) SetWriteDeadline(deadline time.Time) error {
	w.deadlines = append(w.deadlines, deadline)
	return nil
}
func (w *deadlineWriter) Write(p []byte) (int, error) {
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	return w.ResponseRecorder.Write(p)
}
func (w *deadlineWriter) WriteString(s string) (int, error) { return w.Write([]byte(s)) }
func (w *deadlineWriter) FlushError() error {
	if w.flushErr != nil {
		return w.flushErr
	}
	w.ResponseRecorder.Flush()
	if w.onFlush != nil {
		w.onFlush()
	}
	return nil
}

func TestSSEDeadlinesAndWriteFailures(t *testing.T) {
	for _, failure := range []string{"", "write", "flush"} {
		t.Run(failure, func(t *testing.T) {
			c := newTestChat(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w := &deadlineWriter{ResponseRecorder: httptest.NewRecorder(), onFlush: cancel}
			if failure == "write" {
				w.writeErr = io.ErrClosedPipe
			}
			if failure == "flush" {
				w.flushErr = io.ErrClosedPipe
			}
			c.handleStream(w, httptest.NewRequest("GET", "/api/stream", nil).WithContext(ctx))
			if len(w.deadlines) < 2 || w.deadlines[0].IsZero() {
				t.Fatal("missing per-write deadline")
			}
			if failure == "" && !w.deadlines[len(w.deadlines)-1].IsZero() {
				t.Fatal("idle deadline not cleared")
			}
			if len(c.rep.subs) != 0 {
				t.Fatal("subscription leaked")
			}
		})
	}
	c := newTestChat(t)
	rec := httptest.NewRecorder() // no SetWriteDeadline: fail closed before subscribing
	c.handleStream(rec, httptest.NewRequest("GET", "/api/stream", nil))
	assertAPIError(t, rec, 500)
	if len(c.rep.subs) != 0 {
		t.Fatal("unsupported writer subscribed")
	}
}

func TestReporterBoundsAndShutdown(t *testing.T) {
	r := newSSEReporter()
	ch := r.sub()
	for i := 0; i < 33; i++ {
		r.broadcast(map[string]any{"type": "test"})
	}
	for range ch {
	} // full queue must close, not silently discard a message
	if len(r.subs) != 0 {
		t.Fatal("slow subscriber retained")
	}
	for i := 0; i < maxLegacyStreams; i++ {
		if r.sub() == nil {
			t.Fatal("early stream limit")
		}
	}
	if r.sub() != nil {
		t.Fatal("stream limit not enforced")
	}
	r.close()
	if len(r.subs) != 0 || r.sub() != nil {
		t.Fatal("closed reporter accepts subscriptions")
	}
}

func TestWebServerLocalSocketsAndShutdown(t *testing.T) {
	c := newTestChat(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := newWebServer(listener.Addr().String(), c)
	if srv.WriteTimeout != 0 || srv.ReadTimeout <= 0 || srv.IdleTimeout <= 0 {
		t.Fatal("invalid server deadlines")
	}
	done := make(chan error, 1)
	go func() { done <- runWebServer(ctx, srv, listener, c) }()
	t.Cleanup(func() { cancel(); srv.Close() })
	client := &http.Client{Timeout: 3 * time.Second}
	base := "http://" + listener.Addr().String()
	response, err := client.Get(base + "/api/session")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || response.StatusCode != 200 || strings.TrimSpace(string(raw)) != "[]" {
		t.Fatalf("live history: %s %v", raw, err)
	}
	stream, err := client.Get(base + "/api/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	if stream.StatusCode != 200 || stream.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatal("live stream failed")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("idle SSE prevented shutdown")
	}
	if err := c.start("after shutdown"); !errors.Is(err, errStopping) {
		t.Fatalf("shutdown accepted run: %v", err)
	}
	c.rep.mu.Lock()
	remaining := len(c.rep.subs)
	c.rep.mu.Unlock()
	if remaining != 0 {
		t.Fatal("live subscriber leaked")
	}
	client.CloseIdleConnections()
}
