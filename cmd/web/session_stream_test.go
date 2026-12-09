package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/eventstream"
	"github.com/caogenwang/go-tiny-claw/internal/platform/replay"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
)

const streamSID = "s_fixture001"
const streamPath = "/api/v1/sessions/" + streamSID + "/stream"

type streamSource struct {
	historyFixture      // immutable owner-bound SessionAuthorization
	finalized, canceled atomic.Bool
	payload             string
}

func (s *streamSource) HistoryPage(_ context.Context, _ auth.Principal, _ string, after int64, _ int) (replay.Page, bool, error) {
	if after > 4 {
		return replay.Page{}, false, replay.ErrCursorAhead
	}
	end := int64(3)
	if s.finalized.Load() || after == 4 {
		end = 4
	}
	p := replay.Page{NextSeq: strconv.FormatInt(end, 10), HighWaterSeq: "4", HasMore: end < 4}
	for _, e := range []replay.PublicEvent{{Seq: "2", Type: "user/message", Data: map[string]string{"content": s.payload}}, {Seq: "4", Type: "session/end"}} {
		n, _ := strconv.ParseInt(e.Seq, 10, 64)
		if n > after && n <= end {
			p.Items = append(p.Items, e)
		}
	}
	return p, p.HasMore, nil
}
func (s *streamSource) RunWindow(_ context.Context, _ auth.Principal, _ string, known map[string]int64) ([]run.WindowRow, error) {
	snap := queuedSnapshot("r_fixture001")
	v := int64(1)
	if s.canceled.Load() {
		v = 2
		reason := "user_canceled"
		snap.Version, snap.Status, snap.Reason, snap.FinishedAt = "2", run.Canceled, &reason, &snap.CreatedAt
	}
	row := run.WindowRow{ID: snap.ID, Version: v}
	if known[row.ID] != v {
		row.Snapshot = &snap
	}
	return []run.WindowRow{row}, nil
}
func streamPlatform(t *testing.T) (*webPlatform, *http.Cookie, *streamSource) {
	t.Helper()
	p, c, _, _ := runPlatform(t, nil)
	p.local = p.auth.(*auth.Manager)
	corp := workspace.Corpus{ID: "c_fixture001", Name: "fixture", Version: "v1", SHA256: strings.Repeat("a", 64), Directory: "fixture", Readers: []auth.Principal{webOwner}}
	catalog, err := workspace.NewCatalog([]workspace.Corpus{corp})
	if err != nil {
		t.Fatal(err)
	}
	f := &streamSource{historyFixture: historyFixture{j: workspace.Journal{ID: streamSID, Owner: webOwner, CorpusID: corp.ID, CorpusSHA256: corp.SHA256, CorpusVersion: corp.Version}}, payload: "test\nfields"}
	p.history = &historyReader{db: f, catalog: catalog}
	h := eventstream.NewWithState(p.history.streamPage, p.history.streamState)
	p.streams = &sessionStreams{hub: h}
	t.Cleanup(func() { <-h.Close() })
	return p, c, f
}

func streamGET(t *testing.T, srv *httptest.Server, c *http.Cookie, query, last string) *http.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	r, err := http.NewRequestWithContext(ctx, "GET", srv.URL+streamPath+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c != nil {
		r.AddCookie(c)
	}
	if last != "" {
		r.Header.Set("Last-Event-ID", last)
	}
	resp, err := srv.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

type wireEvent struct{ kind, id, data string }

func readWire(t *testing.T, b *bufio.Reader) wireEvent {
	t.Helper()
	var f wireEvent
	for {
		s, err := b.ReadString('\n')
		if err != nil {
			t.Fatal("incomplete event:", err)
		}
		switch {
		case s == "\n":
			if f.kind == "" || !json.Valid([]byte(f.data)) {
				t.Fatal("invalid event")
			}
			return f
		case strings.HasPrefix(s, "event: "):
			f.kind = strings.TrimSuffix(s[7:], "\n")
		case strings.HasPrefix(s, "id: "):
			f.id = strings.TrimSuffix(s[4:], "\n")
			if f.id == "" {
				t.Fatal("empty id resets the content cursor")
			}
		case strings.HasPrefix(s, "data: "):
			f.data = strings.TrimSuffix(s[6:], "\n")
		default:
			t.Fatal("unexpected SSE field")
		}
	}
}
func openWire(t *testing.T, resp *http.Response) *bufio.Reader {
	t.Helper()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" || resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatal("not a platform stream", resp.StatusCode)
	}
	r := bufio.NewReader(resp.Body)
	if f := readWire(t, r); f != (wireEvent{"run_sync", "", `{"session_id":"s_fixture001","refresh_runs":true}`}) {
		t.Fatal("wrong initial event", f)
	}
	return r
}
func wireError(t *testing.T, resp *http.Response, status int, code string) {
	t.Helper()
	defer resp.Body.Close()
	var e errorEnvelope
	if resp.StatusCode != status || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") || json.NewDecoder(resp.Body).Decode(&e) != nil || e.Error.Code != code {
		t.Fatal("expected JSON error", status, code, "got", resp.StatusCode, e.Error.Code)
	}
}
func TestSessionStreamWireReplayAndState(t *testing.T) {
	p, c, f := streamPlatform(t)
	srv := httptest.NewServer(p)
	defer srv.CloseClientConnections()
	t.Cleanup(srv.Close)
	wireError(t, streamGET(t, srv, c, "?after_seq=5", ""), 400, "cursor_out_of_range")
	wireError(t, streamGET(t, srv, c, "?after_seq=x", streamSID+":2"), 400, "invalid_request")
	wireError(t, streamGET(t, srv, c, "", "s_other0001:1"), 400, "invalid_cursor")
	wireError(t, streamGET(t, srv, nil, "", ""), 401, "unauthenticated")
	for _, principal := range []auth.Principal{{TenantID: webOwner.TenantID, UserID: "other"}, {TenantID: "other", UserID: webOwner.UserID}} {
		other, _, err := p.local.Issue(principal)
		if err != nil {
			t.Fatal(err)
		}
		wireError(t, streamGET(t, srv, other, "?after_seq=100", ""), 404, "not_found")
	}
	a := streamGET(t, srv, c, "", "")
	b := openWire(t, a)
	var last string
	for last == "" {
		e := readWire(t, b)
		switch e.kind {
		case "run_state":
			if e.id != "" {
				t.Fatal(e)
			}
		case "content":
			if e.id != streamSID+":2" || !strings.Contains(e.data, `test\nfields`) {
				t.Fatal(e)
			}
			last = e.id
		default:
			t.Fatal(e)
		}
	}
	// Do not acknowledge the next checkpoint even if it already reached the socket buffer.
	// Keep the group alive across reconnect (also exercises the shared interval cache).
	resume := streamGET(t, srv, c, "?after_seq=99", last)
	in := openWire(t, resume)
	a.Body.Close()
	var checkpoint, queued bool
	for !checkpoint || !queued {
		e := readWire(t, in)
		switch e.kind {
		case "checkpoint":
			if checkpoint || e.id != streamSID+":3" {
				t.Fatal(e)
			}
			checkpoint = true
		case "run_state":
			if queued || e.id != "" || !strings.Contains(e.data, `"status":"queued"`) {
				t.Fatal(e)
			}
			queued = true
		default:
			t.Fatal("duplicated content or premature end", e)
		}
	}
	f.canceled.Store(true)
	p.streams.hub.Wake(streamSID)
	if e := readWire(t, in); e.kind != "run_state" || e.id != "" || !strings.Contains(e.data, `"version":"2"`) || !strings.Contains(e.data, `"status":"canceled"`) {
		t.Fatal("cancel moved content or end escaped barrier", e)
	}
	f.finalized.Store(true)
	p.streams.hub.Wake(streamSID)
	if e := readWire(t, in); e.kind != "content" || e.id != streamSID+":4" || !strings.Contains(e.data, `"session/end"`) {
		t.Fatal(e)
	}
}
func TestSessionStreamIdleRevocation(t *testing.T) {
	for _, mode := range []string{"logout", "grant", "expiry"} {
		t.Run(mode, func(t *testing.T) {
			p, c, _ := streamPlatform(t)
			if mode == "expiry" {
				m, err := auth.New("http://127.0.0.1:8787", false, 4, time.Second)
				if err != nil {
					t.Fatal(err)
				}
				p.local, p.auth = m, m
				c, _, err = m.Issue(webOwner)
				if err != nil {
					t.Fatal(err)
				}
			}
			srv := httptest.NewServer(p)
			t.Cleanup(srv.Close)
			defer srv.CloseClientConnections()
			resp := streamGET(t, srv, c, "?after_seq=3", "")
			in := openWire(t, resp)
			if e := readWire(t, in); e.kind != "run_state" {
				t.Fatal(e)
			}
			code := "unauthenticated"
			switch mode {
			case "logout":
				r := platformRequest("GET", streamPath, "", c, "")
				id, err := p.local.Authenticate(r)
				if err != nil {
					t.Fatal("fixture identity invalid")
				}
				logout := platformRequest("POST", "/auth/logout", "{}", c, id.CSRFToken)
				rec := httptest.NewRecorder()
				p.ServeHTTP(rec, logout)
				if rec.Code != 204 {
					t.Fatal("logout rejected", rec.Code)
				}
			case "grant":
				if err := p.history.catalog.SetReaders("c_fixture001", nil); err != nil {
					t.Fatal(err)
				}
				code = "not_found"
			}
			e := readWire(t, in)
			var env errorEnvelope
			if e.kind != "stream_error" || e.id != "" || json.Unmarshal([]byte(e.data), &env) != nil || env.Error.Code != code || env.Error.RequestID == "" {
				t.Fatal(e)
			}
			if _, err := in.ReadByte(); err != io.EOF {
				t.Fatal("did not close", err)
			}
			status := 401
			if mode == "grant" {
				status = 404
			}
			wireError(t, streamGET(t, srv, c, "", ""), status, code)
		})
	}
}
func TestSessionStreamRechecksBetweenFlushes(t *testing.T) {
	p, c, _ := streamPlatform(t)
	w := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	w.onFlush = func() {
		if err := p.history.catalog.SetReaders("c_fixture001", nil); err != nil {
			t.Fatal(err)
		}
	}
	p.ServeHTTP(w, platformRequest("GET", streamPath, "", c, ""))
	in := bufio.NewReader(w.Body)
	if readWire(t, in).kind != "run_sync" || readWire(t, in).kind != "stream_error" || len(w.deadlines) != 5 {
		t.Fatal("prefetched batch delivered after revocation or missing flush deadline")
	}
	if _, err := in.ReadByte(); err != io.EOF {
		t.Fatal("unexpected bytes")
	}
}
func TestSessionStreamQuotaAndStop(t *testing.T) {
	p, c, _ := streamPlatform(t)
	ctx, cancel := context.WithCancel(context.Background())
	p.lifecycle = &webRuntime{ctx: ctx, cancel: cancel, accepting: true, replay: p.streams.hub}
	defer p.lifecycle.Stop()
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	defer srv.CloseClientConnections()
	var sockets []*http.Response
	for range streamsPerUser {
		r := streamGET(t, srv, c, "?after_seq=3", "")
		openWire(t, r)
		sockets = append(sockets, r)
	}
	denied := streamGET(t, srv, c, "", "")
	if denied.Header.Get("Retry-After") == "" {
		t.Fatal("missing backoff")
	}
	wireError(t, denied, 429, "quota_exceeded")
	sockets[0].Body.Close()
	var replacement *http.Response
	until := time.Now().Add(2 * time.Second)
	for time.Now().Before(until) {
		r := streamGET(t, srv, c, "?after_seq=3", "")
		if r.StatusCode == 200 {
			replacement = r
			break
		}
		wireError(t, r, 429, "quota_exceeded")
		time.Sleep(time.Millisecond)
	}
	if replacement == nil {
		t.Fatal("closed socket retained slot")
	}
	openWire(t, replacement)
	done := make(chan struct{})
	go func() { p.lifecycle.Close(nil); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("active handlers not joined")
	}
	if p.streams.active != ([maxStreamConnections]auth.Principal{}) {
		t.Fatal("network slots leaked")
	}
	wireError(t, streamGET(t, srv, c, "", ""), 503, "service_unavailable")
}
func TestSessionStreamAdmissionLimits(t *testing.T) {
	var s sessionStreams
	var releases []func()
	for i := 0; i < maxStreamConnections; i++ {
		p := auth.Principal{TenantID: fmt.Sprint("t", i/streamsPerTenant), UserID: fmt.Sprint("u", i/streamsPerUser)}
		release, _ := s.reserve(p)
		if release == nil {
			t.Fatal("early refusal", i)
		}
		releases = append(releases, release)
	}
	for _, tc := range []struct {
		p     auth.Principal
		quota bool
	}{{auth.Principal{TenantID: "t0", UserID: "else"}, true}, {auth.Principal{TenantID: "else", UserID: "else"}, false}} {
		if release, quota := s.reserve(tc.p); release != nil || quota != tc.quota {
			t.Fatal("wrong limit", tc)
		}
	}
	for _, release := range releases {
		release()
	}
}

// The client stops reading after run_sync. Reduce socket buffers so a large
// public frame cannot flush, and observe a server-side timeout, not a client
// timeout or an intentionally closed socket. A second socket remains usable.
type slowWriter struct {
	http.ResponseWriter
	failed chan error
}

func (w slowWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w slowWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	if err != nil {
		select {
		case w.failed <- err:
		default:
		}
	}
	return n, err
}
func (w slowWriter) FlushError() error {
	err := http.NewResponseController(w.ResponseWriter).Flush()
	if err != nil {
		select {
		case w.failed <- err:
		default:
		}
	}
	return err
}
func TestSessionStreamSlowSocket(t *testing.T) {
	p, c, f := streamPlatform(t)
	f.payload = strings.Repeat("x", 4<<20)
	failed := make(chan error, 1)
	joined := make(chan struct{})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery == "" {
			defer close(joined)
			p.ServeHTTP(slowWriter{w, failed}, r)
			return
		}
		p.ServeHTTP(w, r)
	}))
	srv.Config.ConnState = func(c net.Conn, state http.ConnState) {
		if state == http.StateNew {
			if err := c.(*net.TCPConn).SetWriteBuffer(8192); err != nil {
				t.Error(err)
			}
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	defer srv.CloseClientConnections()
	slow := streamGET(t, srv, c, "", "")
	openWire(t, slow)
	other := streamGET(t, srv, c, "?after_seq=3", "")
	if e := readWire(t, openWire(t, other)); e.kind != "run_state" {
		t.Fatal(e)
	}
	select {
	case err := <-failed:
		var n net.Error
		if !errors.As(err, &n) || !n.Timeout() {
			t.Fatal("not a network deadline", err)
		}
	case <-time.After(sseWriteTimeout + 3*time.Second):
		t.Fatal("unbounded write")
	}
	select {
	case <-joined:
	case <-time.After(time.Second):
		t.Fatal("timeout did not release handler")
	}
	p.streams.mu.Lock()
	active := 0
	for _, x := range p.streams.active {
		if x == webOwner {
			active++
		}
	}
	p.streams.mu.Unlock()
	if active != 1 {
		t.Fatal("slow socket did not release its slot", active)
	}
}
