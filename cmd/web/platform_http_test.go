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
	"sync/atomic"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
)

var webOwner = auth.Principal{TenantID: "tenant_one", UserID: "user_one"}

type fixtureOwners struct {
	calls atomic.Int32
	fail  bool
}

func (s *fixtureOwners) authorize(p auth.Principal, id, expected string) error {
	s.calls.Add(1)
	if s.fail {
		return errors.New("INTERNAL_DATABASE_SENTINEL")
	}
	if p != webOwner || id != expected {
		return workspace.ErrNotFound
	}
	return nil
}
func (s *fixtureOwners) AuthorizeSession(_ context.Context, p auth.Principal, id string) error {
	return s.authorize(p, id, "s_fixture001")
}
func (s *fixtureOwners) AuthorizeRun(_ context.Context, p auth.Principal, id string) error {
	return s.authorize(p, id, "r_fixture001")
}

func platformRequest(method, path, body string, cookie *http.Cookie, csrf string) *http.Request {
	r := httptest.NewRequest(method, "http://127.0.0.1:8787"+path, strings.NewReader(body))
	if cookie != nil {
		r.AddCookie(cookie)
	}
	r.Header.Set("Origin", "http://127.0.0.1:8787")
	r.Header.Set("X-CSRF-Token", csrf)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Idempotency-Key", "fixture_key_123456789")
	return r
}

func TestEveryV1PathRequiresTrustedIdentity(t *testing.T) {
	m, _ := auth.New("http://127.0.0.1:8787", false, 10, time.Hour)
	owners := &fixtureOwners{}
	p := &webPlatform{auth: m, owners: owners}
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/api/v1/corpora", ""}, {"GET", "/api/v1/sessions", ""}, {"POST", "/api/v1/sessions", "{}"},
		{"GET", "/api/v1/sessions/s_fixture001/runs", ""}, {"POST", "/api/v1/sessions/s_fixture001/runs", `{"prompt":"hello"}`},
		{"GET", "/api/v1/runs/r_fixture001", ""}, {"POST", "/api/v1/runs/r_fixture001/cancel", "{}"},
		{"GET", "/api/v1/sessions/s_fixture001/events", ""}, {"GET", "/api/v1/sessions/s_fixture001/stream", ""},
	} {
		r := platformRequest(tc.method, tc.path, tc.body, nil, "")
		r.Header.Set("X-Tenant-ID", webOwner.TenantID)
		r.Header.Set("X-User-ID", webOwner.UserID)
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, r)
		assertAPIError(t, rec, 401)
	}
	if owners.calls.Load() != 0 {
		t.Fatal("resource lookup preceded authentication")
	}
	cookie, csrf, err := m.Issue(webOwner)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/v1/sessions", "/api/v1/sessions/s_fixture001/runs", "/api/v1/runs/r_fixture001/cancel"} {
		r := platformRequest("POST", path, "{}", cookie, csrf)
		r.Header.Set("Origin", "http://evil.example")
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, r)
		assertAPIError(t, rec, 403)
		var envelope errorEnvelope
		json.Unmarshal(rec.Body.Bytes(), &envelope)
		if envelope.Error.Code != "csrf_rejected" {
			t.Fatal("CSRF code differs from OpenAPI")
		}
	}
	if owners.calls.Load() != 0 {
		t.Fatal("resource lookup preceded CSRF validation")
	}
	noAuth := &webPlatform{}
	rec := httptest.NewRecorder()
	noAuth.ServeHTTP(rec, platformRequest("GET", "/api/v1/corpora", "", cookie, csrf))
	assertAPIError(t, rec, 401)
}

func TestOwnershipBeforeHistoryStreamRunCancelAndReplay(t *testing.T) {
	m, _ := auth.New("http://127.0.0.1:8787", false, 10, time.Hour)
	owners := &fixtureOwners{}
	p := &webPlatform{auth: m, owners: owners}
	for _, principal := range []auth.Principal{webOwner, {TenantID: webOwner.TenantID, UserID: "another"}, {TenantID: "another", UserID: webOwner.UserID}} {
		cookie, csrf, err := m.Issue(principal)
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct{ method, path, body string }{
			{"GET", "/api/v1/sessions/s_fixture001/events", ""}, {"GET", "/api/v1/sessions/s_fixture001/stream", ""},
			{"GET", "/api/v1/sessions/s_fixture001/runs", ""}, {"POST", "/api/v1/sessions/s_fixture001/runs", `{"prompt":"hello"}`},
			{"GET", "/api/v1/runs/r_fixture001", ""}, {"POST", "/api/v1/runs/r_fixture001/cancel", "{}"},
			{"POST", "/api/v1/sessions", `{"restart_from_run_id":"r_fixture001","acknowledge_uncertainty":true}`},
		} {
			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, platformRequest(tc.method, tc.path, tc.body, cookie, csrf))
			want := 404
			if principal == webOwner {
				want = 503
			}
			assertAPIError(t, rec, want)
			if strings.Contains(rec.Body.String(), "INTERNAL_") || strings.Contains(rec.Body.String(), "workdir") {
				t.Fatal("internal data exposed")
			}
			if want == 503 && rec.Header().Get("Retry-After") != "1" {
				t.Fatal("dependency gate missing retry advice")
			}
		}
	}
	cookie, csrf, _ := m.Issue(webOwner)
	for _, path := range []string{"/api/v1/sessions/s_missing001/events", "/api/v1/runs/r_missing001"} {
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, platformRequest("GET", path, "", cookie, csrf))
		assertAPIError(t, rec, 404)
	}
	owners.fail = true
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, platformRequest("GET", "/api/v1/sessions/s_fixture001/events", "", cookie, csrf))
	assertAPIError(t, rec, 503)
	if strings.Contains(rec.Body.String(), "INTERNAL_DATABASE_SENTINEL") {
		t.Fatal("database error leaked")
	}
}

func TestPlatformRejectsBodyAndCursorSmuggling(t *testing.T) {
	m, _ := auth.New("http://127.0.0.1:8787", false, 10, time.Hour)
	cookie, csrf, _ := m.Issue(webOwner)
	p := &webPlatform{auth: m, owners: &fixtureOwners{}}
	for _, tc := range []struct{ path, body string }{
		{"/api/v1/sessions", `{"workdir":"/host"}`}, {"/api/v1/sessions", `{"tenant_id":"admin"}`},
		{"/api/v1/sessions", `{"corpus_id":null}`}, {"/api/v1/sessions", `{"acknowledge_uncertainty":true}`},
		{"/api/v1/sessions", `{"restart_from_run_id":"r_fixture001","acknowledge_uncertainty":false}`},
		{"/api/v1/sessions", `{"corpus_id":"c_fixture001","restart_from_run_id":"r_fixture001","acknowledge_uncertainty":true}`},
		{"/api/v1/sessions/s_fixture001/runs", `{"prompt":"a","Prompt":"b"}`},
		{"/api/v1/sessions/s_fixture001/runs", `{"prompt":"a","prompt":"b"}`},
		{"/api/v1/sessions/s_fixture001/runs", `{"prompt":"　"}`},
		{"/api/v1/runs/r_fixture001/cancel", `{"force":true}`},
	} {
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, platformRequest("POST", tc.path, tc.body, cookie, csrf))
		assertAPIError(t, rec, 400)
	}
	r := platformRequest("POST", "/api/v1/sessions", strings.Repeat(" ", maxRequestBytes+1), cookie, csrf)
	r.ContentLength = -1
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, r)
	assertAPIError(t, rec, 413)
	for _, path := range []string{
		"/api/v1/sessions/s_fixture001/stream?token=secret", "/api/v1/sessions/s_fixture001/events?after_seq=01",
		"/api/v1/sessions/s_fixture001/events?after_seq=9223372036854775808", "/api/v1/sessions/s_fixture001/events?limit=501",
		"/api/v1/sessions?limit=0", "/api/v1/sessions?limit=1&limit=2",
	} {
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, platformRequest("GET", path, "", cookie, csrf))
		assertAPIError(t, rec, 400)
	}
	r = platformRequest("GET", "/api/v1/sessions/s_fixture001/stream", "", cookie, csrf)
	r.Header.Set("Last-Event-ID", "s_another001:1")
	rec = httptest.NewRecorder()
	p.ServeHTTP(rec, r)
	assertAPIError(t, rec, 400)
}

func TestLegacyRoutesAreNotMountedAndLoginIsExplicit(t *testing.T) {
	p := &webPlatform{}
	for _, path := range []string{"/api/message", "/api/session", "/api/stream", "/api/cancel", "/auth/local/login"} {
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, platformRequest("POST", path, "{}", nil, ""))
		assertAPIError(t, rec, 404)
	}
	state := t.TempDir()
	login, err := localLoginAdapter(state, []auth.Principal{webOwner})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(state, "local-login.json"))
	if err != nil {
		t.Fatal(err)
	}
	var credentials []localCredential
	if err := json.Unmarshal(raw, &credentials); err != nil {
		t.Fatal(err)
	}
	m, _ := auth.New("http://127.0.0.1:8787", false, 10, time.Hour)
	p = &webPlatform{auth: m, local: m, localLogin: login}
	body, _ := json.Marshal(map[string]string{"login_token": credentials[0].Token})
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, platformRequest("POST", "/auth/local/login", string(body), nil, ""))
	if rec.Code != 200 || len(rec.Result().Cookies()) != 1 {
		t.Fatal("local adapter did not issue browser session")
	}
	var bootstrap struct {
		CSRF string `json:"csrf_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &bootstrap); err != nil {
		t.Fatal(err)
	}
	cookie := rec.Result().Cookies()[0]
	rec = httptest.NewRecorder()
	p.ServeHTTP(rec, platformRequest("POST", "/auth/logout", "{}", cookie, bootstrap.CSRF))
	if rec.Code != 204 {
		t.Fatal("logout failed")
	}
	rec = httptest.NewRecorder()
	p.ServeHTTP(rec, platformRequest("GET", "/auth/session", "", cookie, ""))
	assertAPIError(t, rec, 401)
	// Restart reuses credentials without overwriting; identity changes fail closed.
	if _, err := localLoginAdapter(state, []auth.Principal{webOwner}); err != nil {
		t.Fatal(err)
	}
	if _, err := localLoginAdapter(state, []auth.Principal{{TenantID: "other", UserID: "other"}}); err == nil {
		t.Fatal("existing credential identity silently rebound")
	}
}

func TestPlatformActualSocketAndShutdown(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	origin := "http://" + listener.Addr().String()
	m, err := auth.New(origin, false, 10, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cookie, _, err := m.Issue(webOwner)
	if err != nil {
		t.Fatal(err)
	}
	platform := &webPlatform{auth: m, owners: &fixtureOwners{}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runWebServer(ctx, newHTTPServer(listener.Addr().String(), platform), listener, platform)
	}()
	client := &http.Client{Timeout: 3 * time.Second}
	req, err := http.NewRequest("GET", origin+"/api/v1/sessions/s_fixture001/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(cookie)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if resp.StatusCode != 503 || readErr != nil || closeErr != nil {
		t.Fatal("unsafe stream opened before safe projection was ready")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("HTTP shutdown stuck")
	}
}
