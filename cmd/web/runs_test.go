package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	platformrun "github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

func queuedSnapshot(rid string) platformrun.Snapshot {
	return platformrun.Snapshot{ID: rid, SessionID: "s_fixture001", Version: "1", Status: platformrun.Queued,
		CreatedAt: time.Date(2026, 12, 8, 1, 2, 3, 0, time.UTC), RecordedUsage: platformrun.RecordedUsage{Completeness: "unknown"}}
}

// fixtureRuns is a synthetic service, not PostgreSQL. It records inputs and
// returns preset results so HTTP mapping is checked without a database.
type fixtureRuns struct {
	submitErr, getErr, cancelErr error
	accepted                     storage.AcceptedRun
	snapshot                     platformrun.Snapshot
	key, prompt                  string
	calls                        atomic.Int32
}

func (f *fixtureRuns) Submit(_ context.Context, p auth.Principal, sid, key, prompt string) (storage.AcceptedRun, error) {
	f.calls.Add(1)
	if p != webOwner || sid != "s_fixture001" {
		return storage.AcceptedRun{}, workspace.ErrNotFound
	}
	f.key, f.prompt = key, prompt
	return f.accepted, f.submitErr
}
func (f *fixtureRuns) Get(_ context.Context, p auth.Principal, rid string) (platformrun.Snapshot, error) {
	f.calls.Add(1)
	return f.snapshot, f.getErr
}
func (f *fixtureRuns) Cancel(_ context.Context, p auth.Principal, rid string) (platformrun.Snapshot, error) {
	f.calls.Add(1)
	return f.snapshot, f.cancelErr
}

func runPlatform(t *testing.T, runs runService) (*webPlatform, *http.Cookie, string, func(method, path, body string) *httptest.ResponseRecorder) {
	t.Helper()
	m, _ := auth.New("http://127.0.0.1:8787", false, 10, time.Hour)
	cookie, csrf, err := m.Issue(webOwner)
	if err != nil {
		t.Fatal(err)
	}
	p := &webPlatform{auth: m, owners: &fixtureOwners{}, runs: runs}
	return p, cookie, csrf, func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, platformRequest(method, path, body, cookie, csrf))
		return rec
	}
}

func TestRunRoutesReturnDurableSnapshotsAndReplayBytes(t *testing.T) {
	snap := queuedSnapshot("r_fixture001")
	raw, _ := json.Marshal(snap)
	runs := &fixtureRuns{accepted: storage.AcceptedRun{RunID: "r_fixture001", Response: raw}, snapshot: snap}
	_, _, _, do := runPlatform(t, runs)
	prompt := "  检查配置\n"
	body, _ := json.Marshal(map[string]string{"prompt": prompt})
	var first []byte
	for i := 0; i < 2; i++ {
		rec := do("POST", "/api/v1/sessions/s_fixture001/runs", string(body))
		if rec.Code != 202 || rec.Header().Get("Location") != "/api/v1/runs/r_fixture001" || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
			t.Fatalf("submit status=%d location=%q", rec.Code, rec.Header().Get("Location"))
		}
		if !bytes.Equal(rec.Body.Bytes(), raw) {
			t.Fatal("accepted response was re-encoded instead of replayed verbatim")
		}
		if first != nil && !bytes.Equal(first, rec.Body.Bytes()) {
			t.Fatal("replay body changed")
		}
		first = rec.Body.Bytes()
		runs.accepted.Replayed = true
	}
	if runs.prompt != prompt || runs.key != "fixture_key_123456789" {
		t.Fatal("prompt was normalized or key lost before fingerprinting")
	}
	for _, tc := range []struct{ method, path string }{{"GET", "/api/v1/runs/r_fixture001"}, {"POST", "/api/v1/runs/r_fixture001/cancel"}} {
		rec := do(tc.method, tc.path, "")
		var got platformrun.Snapshot
		dec := json.NewDecoder(rec.Body)
		dec.DisallowUnknownFields()
		if rec.Code != 200 || dec.Decode(&got) != nil || got.ID != snap.ID || got.Status != snap.Status || got.Version != "1" {
			t.Fatalf("%s %s status=%d", tc.method, tc.path, rec.Code)
		}
	}
	// Cancel accepts an empty body as well as {}.
	if rec := do("POST", "/api/v1/runs/r_fixture001/cancel", "{}"); rec.Code != 200 {
		t.Fatal("cancel with {} rejected")
	}
}

func TestRunRoutesKeepOtherOperationsGatedAndOwnershipFirst(t *testing.T) {
	runs := &fixtureRuns{snapshot: queuedSnapshot("r_fixture001")}
	p, _, _, do := runPlatform(t, runs)
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/api/v1/corpora", ""}, {"GET", "/api/v1/sessions", ""}, {"POST", "/api/v1/sessions", "{}"},
		{"POST", "/api/v1/sessions", `{"restart_from_run_id":"r_fixture001","acknowledge_uncertainty":true}`},
		{"GET", "/api/v1/sessions/s_fixture001/runs", ""}, {"GET", "/api/v1/sessions/s_fixture001/events", ""},
		{"GET", "/api/v1/sessions/s_fixture001/stream", ""},
	} {
		assertAPIError(t, do(tc.method, tc.path, tc.body), 503)
	}
	if runs.calls.Load() != 0 {
		t.Fatal("gated operation reached the run service")
	}
	// Foreign/missing targets are rejected by ownership before the service.
	for _, tc := range []struct{ method, path, body string }{
		{"POST", "/api/v1/sessions/s_missing001/runs", `{"prompt":"x"}`},
		{"GET", "/api/v1/runs/r_missing001", ""}, {"POST", "/api/v1/runs/r_missing001/cancel", ""},
	} {
		assertAPIError(t, do(tc.method, tc.path, tc.body), 404)
	}
	other, _ := auth.New("http://127.0.0.1:8787", false, 10, time.Hour)
	p.auth = other
	cookie, otherCSRF, _ := other.Issue(auth.Principal{TenantID: webOwner.TenantID, UserID: "another"})
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, platformRequest("GET", "/api/v1/runs/r_fixture001", "", cookie, otherCSRF))
	assertAPIError(t, rec, 404)
	// Invalid bodies, missing keys and CSRF still fail before the service.
	p, cookie, csrf, do := runPlatform(t, runs)
	assertAPIError(t, do("POST", "/api/v1/sessions/s_fixture001/runs", `{"prompt":"   "}`), 400)
	assertAPIError(t, do("POST", "/api/v1/runs/r_fixture001/cancel", `{"force":true}`), 400)
	for _, mutate := range []func(*http.Request){
		func(r *http.Request) { r.Header.Del("Idempotency-Key") },
		func(r *http.Request) { r.Header.Set("Idempotency-Key", "short") },
		func(r *http.Request) { r.Header.Set("X-CSRF-Token", "wrong-token-value-123") },
	} {
		req := platformRequest("POST", "/api/v1/sessions/s_fixture001/runs", `{"prompt":"x"}`, cookie, csrf)
		mutate(req)
		rec = httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		if rec.Code != 400 && rec.Code != 403 {
			t.Fatalf("invalid key/CSRF status=%d", rec.Code)
		}
	}
	if runs.calls.Load() != 0 {
		t.Fatal("rejected request reached the run service")
	}
}

func TestRunErrorsMapToContractWithoutLeakingCauses(t *testing.T) {
	sentinel := errors.New("INTERNAL_SQL_SENTINEL /host/path")
	for _, tc := range []struct {
		err    error
		status int
		code   string
		retry  string
	}{
		{workspace.ErrNotFound, 404, "not_found", ""},
		{storage.ErrRecoveryRequired, 409, "recovery_required", ""},
		{storage.ErrDeletionInProgress, 409, "deletion_in_progress", ""},
		{storage.ErrIdempotencyConflict, 409, "idempotency_conflict", ""},
		{workspace.ErrCorpusUnavailable, 409, "corpus_unavailable", ""},
		{storage.ErrQuota, 429, "quota_exceeded", "5"},
		{storage.ErrOverload, 503, "service_unavailable", "1"},
		{errors.Join(scheduler.ErrPermitLost, sentinel), 503, "service_unavailable", "1"},
		{context.DeadlineExceeded, 503, "service_unavailable", "1"},
		{sentinel, 503, "service_unavailable", "1"},
		{errors.Join(session.ErrCorrupt, sentinel), 500, "internal_error", ""},
		{storage.ErrRunInput, 500, "internal_error", ""},
	} {
		runs := &fixtureRuns{submitErr: tc.err, getErr: tc.err, cancelErr: tc.err}
		_, _, _, do := runPlatform(t, runs)
		for _, req := range []struct{ method, path, body string }{
			{"POST", "/api/v1/sessions/s_fixture001/runs", `{"prompt":"x"}`},
			{"GET", "/api/v1/runs/r_fixture001", ""}, {"POST", "/api/v1/runs/r_fixture001/cancel", ""},
		} {
			rec := do(req.method, req.path, req.body)
			assertAPIError(t, rec, tc.status)
			var envelope errorEnvelope
			json.Unmarshal(rec.Body.Bytes(), &envelope)
			if envelope.Error.Code != tc.code || rec.Header().Get("Retry-After") != tc.retry || rec.Header().Get("Location") != "" {
				t.Fatalf("%v: code=%s retry=%q", tc.err, envelope.Error.Code, rec.Header().Get("Retry-After"))
			}
			if strings.Contains(rec.Body.String(), "INTERNAL_") || strings.Contains(rec.Body.String(), "/host/") {
				t.Fatal("internal cause leaked")
			}
		}
	}
	// A malformed snapshot from storage is never emitted as success.
	bad := queuedSnapshot("r_fixture001")
	bad.Version = "0"
	_, _, _, do := runPlatform(t, &fixtureRuns{snapshot: bad})
	assertAPIError(t, do("GET", "/api/v1/runs/r_fixture001", ""), 500)
}

type fixtureRunStore struct {
	source           storage.AuthorizationSource
	authErr          error
	accepted         storage.AcceptedRun
	acceptErr        error
	cancelErr        error
	accepts, cancels int
	limits           storage.QueueLimits
	key, prompt, sid string
}

func (s *fixtureRunStore) SessionAuthorization(_ context.Context, p auth.Principal, sid string) (storage.AuthorizationSource, error) {
	if s.authErr != nil {
		return storage.AuthorizationSource{}, s.authErr
	}
	return s.source, nil
}
func (s *fixtureRunStore) AcceptRun(_ context.Context, _ *scheduler.Permit, p auth.Principal, sid, key, prompt string, limits storage.QueueLimits) (storage.AcceptedRun, error) {
	s.accepts++
	s.sid, s.key, s.prompt, s.limits = sid, key, prompt, limits
	return s.accepted, s.acceptErr
}
func (s *fixtureRunStore) GetRun(context.Context, auth.Principal, string) (platformrun.Snapshot, error) {
	return queuedSnapshot("r_fixture001"), nil
}
func (s *fixtureRunStore) CancelRun(context.Context, auth.Principal, string) (platformrun.Snapshot, error) {
	s.cancels++
	return queuedSnapshot("r_fixture001"), s.cancelErr
}

func TestDurableRunsRecheckCurrentGrantBeforeAcceptOrReplay(t *testing.T) {
	digest := strings.Repeat("a", 64)
	catalog, err := workspace.NewCatalog([]workspace.Corpus{{ID: "c_fixture001", Name: "fixture", Version: "v1", Directory: "corpus", SHA256: digest, Readers: []auth.Principal{webOwner}}})
	if err != nil {
		t.Fatal(err)
	}
	journal := workspace.Journal{ID: "s_fixture001", Owner: webOwner, CorpusID: "c_fixture001", CorpusVersion: "v1", CorpusSHA256: digest}
	limits := storage.QueueLimits{Global: 8, PerTenant: 4, PerUser: 2, PerSession: 1}
	newRuns := func(store *fixtureRunStore) (*durableRuns, *int, *int) {
		var notified, lost int
		return &durableRuns{db: store, catalog: catalog, limits: limits, notify: func() { notified++ }, lost: func() { lost++ }}, &notified, &lost
	}
	ctx := context.Background()

	store := &fixtureRunStore{source: storage.AuthorizationSource{Journal: journal}, accepted: storage.AcceptedRun{RunID: "r_fixture001"}}
	d, notified, _ := newRuns(store)
	if _, err := d.Submit(ctx, webOwner, "s_fixture001", "fixture_key_123456789", " p "); err != nil {
		t.Fatal(err)
	}
	if store.accepts != 1 || *notified != 1 || store.prompt != " p " || store.limits != limits || store.sid != "s_fixture001" {
		t.Fatal("accepted run not forwarded exactly or Worker not woken")
	}
	store.accepted.Replayed = true
	if _, err := d.Submit(ctx, webOwner, "s_fixture001", "fixture_key_123456789", " p "); err != nil || *notified != 1 {
		t.Fatal("replay must not create work or wake the Worker")
	}

	// Revocation applies to replay too: no cached response, no storage call.
	if err := catalog.SetReaders("c_fixture001", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Submit(ctx, webOwner, "s_fixture001", "fixture_key_123456789", " p "); !errors.Is(err, workspace.ErrNotFound) || store.accepts != 2 {
		t.Fatal("revoked grant reached AcceptRun")
	}
	catalog.SetReaders("c_fixture001", []auth.Principal{webOwner})

	// Same ID, different pinned snapshot: 409 corpus_unavailable, not a new version.
	store.source.Journal.CorpusVersion = "v0"
	if _, err := d.Submit(ctx, webOwner, "s_fixture001", "fixture_key_123456789", "p"); !errors.Is(err, workspace.ErrCorpusUnavailable) || store.accepts != 2 {
		t.Fatal("changed snapshot accepted")
	}
	// Empty-corpus sessions need no grant, but inconsistent provenance is internal.
	store.source.Journal = workspace.Journal{ID: "s_fixture001", Owner: webOwner}
	if _, err := d.Submit(ctx, webOwner, "s_fixture001", "fixture_key_123456789", "p"); err != nil || store.accepts != 3 {
		t.Fatal("empty-corpus session rejected")
	}
	store.source.Journal.CorpusSHA256 = digest
	if _, err := d.Submit(ctx, webOwner, "s_fixture001", "fixture_key_123456789", "p"); !errors.Is(err, workspace.ErrReconcile) || store.accepts != 3 {
		t.Fatal("inconsistent empty-corpus provenance accepted")
	}

	// Ownership/provenance failure precedes acceptance.
	store = &fixtureRunStore{authErr: workspace.ErrNotFound}
	d, notified, lost := newRuns(store)
	if _, err := d.Submit(ctx, webOwner, "s_fixture001", "fixture_key_123456789", "p"); !errors.Is(err, workspace.ErrNotFound) || store.accepts != 0 || *notified != 0 {
		t.Fatal("unowned session reached AcceptRun")
	}

	// Permit loss stops admission; uncertain commit is not an ACK or a wakeup.
	store = &fixtureRunStore{source: storage.AuthorizationSource{Journal: journal}, acceptErr: errors.Join(scheduler.ErrPermitLost, errors.New("x")), accepted: storage.AcceptedRun{RunID: "r_fixture001"}}
	d, notified, lost = newRuns(store)
	got, err := d.Submit(ctx, webOwner, "s_fixture001", "fixture_key_123456789", "p")
	if !errors.Is(err, scheduler.ErrPermitLost) || *lost != 1 || *notified != 0 || got.RunID != "" {
		t.Fatal("permit loss was acknowledged or did not stop the service")
	}
	store.acceptErr = storage.ErrQuota
	if _, err := d.Submit(ctx, webOwner, "s_fixture001", "fixture_key_123456789", "p"); !errors.Is(err, storage.ErrQuota) || *lost != 1 || *notified != 0 {
		t.Fatal("ordinary rejection stopped service or woke Worker")
	}

	// A confirmed cancellation wakes the Worker; a failed one does not.
	if _, err := d.Cancel(ctx, webOwner, "r_fixture001"); err != nil || *notified != 1 {
		t.Fatal("cancel did not wake Worker")
	}
	store.cancelErr = errors.New("uncertain")
	if _, err := d.Cancel(ctx, webOwner, "r_fixture001"); err == nil || *notified != 1 {
		t.Fatal("failed cancel woke Worker")
	}
}

func TestRuntimeConfigRequiresQueueLimits(t *testing.T) {
	c := runtimeConfigFixture()
	if c.validate() != nil {
		t.Fatal("valid fixture rejected")
	}
	for _, l := range []webQueueLimits{{}, {Global: 8, PerTenant: 9, PerUser: 2, PerSession: 1}, {Global: 8, PerTenant: 4, PerUser: 2, PerSession: 3}, {Global: 100001, PerTenant: 1, PerUser: 1, PerSession: 1}} {
		c.QueueLimits = l
		if c.validate() == nil {
			t.Fatalf("invalid queue limits accepted: %+v", l)
		}
	}
}
