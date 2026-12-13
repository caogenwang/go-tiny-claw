package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
)

// fixtureCreationStore is a synthetic stand-in for PostgreSQL. It models only
// the outcomes the coordinator must handle; SQL behavior is tested separately.
type fixtureCreationStore struct {
	begin              *storage.Creation
	beginErr, bindErr  error
	completeErr        error
	releaseCommitted   []byte
	releaseErr         error
	authSource         storage.AuthorizationSource
	authErr            error
	restart            workspace.Journal
	restartErr         error
	bound              *workspace.Journal
	begins, completes  int
	releases           int
	releasedWith       *workspace.Journal
	deletionJournal    workspace.Journal
	prepareDeleteErr   error
	finalizeDeleteErr  error
	prepareDeletes     int
	finalizeDeletes    int
	fingerprint        [32]byte
	completedRestartID string
	completedCorpus    *workspace.PublicCorpus
}

func (s *fixtureCreationStore) RestartSource(context.Context, auth.Principal, string) (workspace.Journal, error) {
	return s.restart, s.restartErr
}
func (s *fixtureCreationStore) SessionAuthorization(context.Context, auth.Principal, string) (storage.AuthorizationSource, error) {
	return s.authSource, s.authErr
}
func (s *fixtureCreationStore) BeginCreation(_ context.Context, p auth.Principal, key string, fp [32]byte) (*storage.Creation, error) {
	s.begins++
	s.fingerprint = fp
	if s.beginErr != nil {
		return nil, s.beginErr
	}
	if s.begin != nil {
		return s.begin, nil
	}
	token, _ := auth.RandomToken()
	return &storage.Creation{Owner: p, Key: key, Fingerprint: fp, Token: token}, nil
}
func (s *fixtureCreationStore) BindCreation(_ context.Context, _ *storage.Creation, j workspace.Journal) error {
	s.bound = &j
	return s.bindErr
}
func (s *fixtureCreationStore) CompleteCreation(_ context.Context, _ *storage.Creation, w *workspace.Workspace, model string, corpus *workspace.PublicCorpus, restartID string) ([]byte, error) {
	s.completes++
	s.completedCorpus, s.completedRestartID = corpus, restartID
	if s.completeErr != nil {
		return nil, s.completeErr
	}
	return json.Marshal(storage.SessionDTO{ID: w.Journal.ID, CreatedAt: time.Unix(1, 0).UTC(), Corpus: corpus})
}
func (s *fixtureCreationStore) ReleaseCreation(_ context.Context, _ *storage.Creation, j *workspace.Journal) ([]byte, error) {
	s.releases++
	s.releasedWith = j
	return s.releaseCommitted, s.releaseErr
}
func (s *fixtureCreationStore) PrepareSessionDeletion(context.Context, auth.Principal, string) (workspace.Journal, error) {
	s.prepareDeletes++
	return s.deletionJournal, s.prepareDeleteErr
}
func (s *fixtureCreationStore) FinalizeSessionDeletion(context.Context, auth.Principal, string) error {
	s.finalizeDeletes++
	return s.finalizeDeleteErr
}

type creationFixture struct {
	manager *workspace.Manager
	roots   workspace.Roots
	catalog *workspace.Catalog
	store   *fixtureCreationStore
	svc     *durableSessions
	faults  int
	permit  error
}

const corpusDigest = "4b227777d4dd1fc61c6f884f48641d02b4d121d3fd328cb08b5531fcacdabf8a"

func newCreationFixture(t *testing.T) *creationFixture {
	t.Helper()
	base := t.TempDir()
	roots := workspace.Roots{Corpora: filepath.Join(base, "corpora"), Workspaces: filepath.Join(base, "workspaces"), State: filepath.Join(base, "state")}
	for _, name := range []string{roots.Corpora, roots.Workspaces, roots.State} {
		if err := os.Mkdir(name, 0700); err != nil {
			t.Fatal(err)
		}
	}
	catalog, err := workspace.NewCatalog([]workspace.Corpus{{ID: "c_fixture001", Name: "fixture", Version: "v1", Directory: "corpus", SHA256: corpusDigest, Readers: []auth.Principal{webOwner}}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := workspace.NewManager(roots, catalog, workspace.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	f := &creationFixture{manager: m, roots: roots, catalog: catalog, store: &fixtureCreationStore{}}
	f.svc = &durableSessions{db: f.store, workspaces: m, catalog: catalog, model: "synthetic-model",
		checkPermit: func(context.Context) error { return f.permit }, fault: func() { f.faults++ }}
	return f
}

// workspaceEntries counts real directories/journals left on disk.
func (f *creationFixture) workspaceEntries(t *testing.T) (dirs, journals int) {
	t.Helper()
	entries, err := os.ReadDir(f.roots.Workspaces)
	if err != nil {
		t.Fatal(err)
	}
	state, err := os.ReadDir(f.roots.State)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range state {
		if strings.HasPrefix(e.Name(), "workspace-s_") {
			journals++
		}
	}
	return len(entries), journals
}

func TestDeleteEmptySessionCommitsFilesystemAndDatabase(t *testing.T) {
	f := newCreationFixture(t)
	raw, err := f.svc.Create(context.Background(), webOwner, "", "", "fixture_key_123456789")
	if err != nil {
		t.Fatal(err)
	}
	var created storage.SessionDTO
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatal(err)
	}
	f.store.deletionJournal = *f.store.bound
	if err := f.svc.DeleteEmpty(context.Background(), webOwner, created.ID); err != nil {
		t.Fatal(err)
	}
	if f.store.prepareDeletes != 1 || f.store.finalizeDeletes != 1 || f.faults != 0 {
		t.Fatalf("delete calls prepare=%d finalize=%d faults=%d", f.store.prepareDeletes, f.store.finalizeDeletes, f.faults)
	}
	if dirs, journals := f.workspaceEntries(t); dirs != 0 || journals != 0 {
		t.Fatalf("workspace evidence remains dirs=%d journals=%d", dirs, journals)
	}
}

func TestDeleteEmptySessionRetainsUncertainFilesystemEvidence(t *testing.T) {
	f := newCreationFixture(t)
	if _, err := f.svc.Create(context.Background(), webOwner, "", "", "fixture_key_123456789"); err != nil {
		t.Fatal(err)
	}
	f.store.deletionJournal = *f.store.bound
	changed := f.store.deletionJournal
	changed.Token = strings.Repeat("x", 43)
	f.store.deletionJournal = changed
	err := f.svc.DeleteEmpty(context.Background(), webOwner, f.store.bound.ID)
	if !errors.Is(err, errCreationRetained) || f.faults != 1 || f.store.finalizeDeletes != 0 {
		t.Fatal("uncertain deletion was not retained")
	}
	if dirs, journals := f.workspaceEntries(t); dirs != 1 || journals != 1 {
		t.Fatal("uncertain deletion removed filesystem evidence")
	}
}

func TestCreateSessionCommitsThenConfirmsWorkspace(t *testing.T) {
	f := newCreationFixture(t)
	raw, err := f.svc.Create(context.Background(), webOwner, "", "", "fixture_key_123456789")
	if err != nil {
		t.Fatal(err)
	}
	var dto storage.SessionDTO
	if json.Unmarshal(raw, &dto) != nil || !workspace.ValidSessionID(dto.ID) || dto.Corpus != nil {
		t.Fatal("invalid session DTO")
	}
	if f.store.bound == nil || f.store.bound.ID != dto.ID || f.store.completes != 1 || f.store.releases != 0 || f.faults != 0 {
		t.Fatal("creation did not bind/commit exactly once")
	}
	if f.store.fingerprint != storage.CreationFingerprint("", "") {
		t.Fatal("fingerprint differs from canonical empty request")
	}
	// Confirmed resources are Ready and can no longer be released as uncommitted.
	j := *f.store.bound
	j.Ready = true
	if err := f.manager.ReleaseUncommitted(context.Background(), j); !errors.Is(err, workspace.ErrReconcile) {
		t.Fatal("ready workspace was releasable")
	}
	if dirs, journals := f.workspaceEntries(t); dirs != 1 || journals != 1 {
		t.Fatal("committed workspace missing")
	}
	// HTTP returns the exact durable bytes as 201 without Location.
	m, _ := auth.New("http://127.0.0.1:8787", false, 10, time.Hour)
	cookie, csrf, _ := m.Issue(webOwner)
	p := &webPlatform{auth: m, owners: &fixtureOwners{}, catalog: f.catalog, sessions: f.svc}
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, platformRequest("POST", "/api/v1/sessions", "{}", cookie, csrf))
	if rec.Code != 201 || rec.Header().Get("Location") != "" || !json.Valid(rec.Body.Bytes()) {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestCreateSessionFailureReleasesRowBeforeWorkspace(t *testing.T) {
	f := newCreationFixture(t)
	f.store.completeErr = errors.New("commit failed")
	_, err := f.svc.Create(context.Background(), webOwner, "", "", "fixture_key_123456789")
	if err == nil || errors.Is(err, errCreationRetained) || f.faults != 0 {
		t.Fatal("settled failure reported as retained or success")
	}
	if f.store.releases != 1 || f.store.releasedWith == nil || f.store.releasedWith.ID != f.store.bound.ID {
		t.Fatal("reservation not released with the prepared journal")
	}
	if dirs, journals := f.workspaceEntries(t); dirs != 0 || journals != 0 {
		t.Fatal("self-prepared workspace not removed after row deletion")
	}
	// The key is reusable: a later attempt creates a fresh workspace.
	f.store.completeErr = nil
	if _, err := f.svc.Create(context.Background(), webOwner, "", "", "fixture_key_123456789"); err != nil {
		t.Fatal(err)
	}
}

func TestCreateSessionUncertainCommitHonorsCommittedResponse(t *testing.T) {
	f := newCreationFixture(t)
	f.store.completeErr = errors.New("commit ACK lost")
	f.store.releaseCommitted = []byte(`{"committed":true}`)
	raw, err := f.svc.Create(context.Background(), webOwner, "", "", "fixture_key_123456789")
	if err != nil || !bytes.Equal(raw, f.store.releaseCommitted) {
		t.Fatal("committed creation was not returned after uncertain ACK")
	}
	if dirs, journals := f.workspaceEntries(t); dirs != 1 || journals != 1 {
		t.Fatal("committed workspace was deleted")
	}
	j := *f.store.bound
	j.Ready = true
	if err := f.manager.ReleaseUncommitted(context.Background(), j); !errors.Is(err, workspace.ErrReconcile) {
		t.Fatal("committed workspace not confirmed")
	}
}

func TestCreateSessionUnsettledEvidenceIsRetainedAndStopsService(t *testing.T) {
	for _, mode := range []string{"release_error", "permit_lost"} {
		f := newCreationFixture(t)
		if mode == "release_error" {
			f.store.completeErr = errors.New("commit failed")
			f.store.releaseErr = errors.New("database unreachable")
		} else {
			f.permit = errors.New("permit lost")
		}
		_, err := f.svc.Create(context.Background(), webOwner, "", "", "fixture_key_123456789")
		if !errors.Is(err, errCreationRetained) || f.faults != 1 {
			t.Fatalf("%s: uncertainty not retained or service not stopped", mode)
		}
		if mode == "permit_lost" && (f.store.completes != 0 || f.store.releases != 0) {
			t.Fatal("commit or release attempted without the permit")
		}
		if dirs, journals := f.workspaceEntries(t); dirs != 1 || journals != 1 {
			t.Fatalf("%s: retained evidence deleted", mode)
		}
		rec := httptest.NewRecorder()
		writeCreateError(rec, err)
		assertAPIError(t, rec, 503)
		if rec.Header().Get("Retry-After") != "1" || strings.Contains(rec.Body.String(), "database") {
			t.Fatal("retained failure leaked cause or lacks retry advice")
		}
	}
}

func TestCreateSessionReplayAndRestartRecheckAuthorization(t *testing.T) {
	ctx := context.Background()
	f := newCreationFixture(t)
	journal := workspace.Journal{ID: "s_fixture001", Owner: webOwner, CorpusID: "c_fixture001", CorpusVersion: "v1", CorpusSHA256: corpusDigest}
	f.store.begin = &storage.Creation{Owner: webOwner, SessionID: "s_fixture001", Response: []byte(`{"id":"s_fixture001"}`)}
	f.store.authSource = storage.AuthorizationSource{Journal: journal}
	raw, err := f.svc.Create(ctx, webOwner, "c_fixture001", "", "fixture_key_123456789")
	if err != nil || string(raw) != `{"id":"s_fixture001"}` {
		t.Fatal("replay did not return durable bytes")
	}
	f.catalog.SetReaders("c_fixture001", nil)
	if _, err := f.svc.Create(ctx, webOwner, "c_fixture001", "", "fixture_key_123456789"); !errors.Is(err, workspace.ErrNotFound) {
		t.Fatal("revoked grant read cached creation response")
	}
	if dirs, _ := f.workspaceEntries(t); dirs != 0 {
		t.Fatal("replay prepared a workspace")
	}

	// Restart: status and pinned-source grant precede any reservation.
	f = newCreationFixture(t)
	f.store.restartErr = storage.ErrRestartNotInterrupted
	if _, err := f.svc.Create(ctx, webOwner, "", "r_fixture001", "fixture_key_123456789"); !errors.Is(err, storage.ErrRestartNotInterrupted) || f.store.begins != 0 {
		t.Fatal("non-interrupted restart reserved a key")
	}
	f.store.restartErr = nil
	f.store.restart = journal
	f.catalog.SetReaders("c_fixture001", nil)
	if _, err := f.svc.Create(ctx, webOwner, "", "r_fixture001", "fixture_key_123456789"); !errors.Is(err, workspace.ErrNotFound) || f.store.begins != 0 {
		t.Fatal("revoked restart source reserved a key")
	}
	f.catalog.SetReaders("c_fixture001", []auth.Principal{webOwner})
	f.store.restart.CorpusVersion = "v0"
	if _, err := f.svc.Create(ctx, webOwner, "", "r_fixture001", "fixture_key_123456789"); !errors.Is(err, workspace.ErrCorpusUnavailable) || f.store.begins != 0 {
		t.Fatal("changed restart snapshot reserved a key")
	}
	// Empty-source restart: fingerprint excludes corpus and records restart ID.
	f.store.restart = workspace.Journal{ID: "s_fixture002", Owner: webOwner}
	if _, err := f.svc.Create(ctx, webOwner, "", "r_fixture001", "fixture_key_123456789"); err != nil {
		t.Fatal(err)
	}
	if f.store.fingerprint != storage.CreationFingerprint("", "r_fixture001") || f.store.completedRestartID != "r_fixture001" || f.store.completedCorpus != nil {
		t.Fatal("restart creation lost its pinned source or restart ID")
	}
}

func TestReleaseUncommittedRetainsForeignOrChangedEvidence(t *testing.T) {
	ctx := context.Background()
	f := newCreationFixture(t)
	w, err := f.manager.Prepare(ctx, webOwner, "")
	if err != nil {
		t.Fatal(err)
	}
	other := w.Journal
	other.Token = strings.Repeat("x", 43)
	if err := f.manager.ReleaseUncommitted(ctx, other); !errors.Is(err, workspace.ErrReconcile) {
		t.Fatal("changed journal released")
	}
	unknown := filepath.Join(filepath.Dir(w.WorkDir), "unexpected")
	if err := os.WriteFile(unknown, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := f.manager.ReleaseUncommitted(ctx, w.Journal); !errors.Is(err, workspace.ErrReconcile) {
		t.Fatal("container with unknown entry released")
	}
	if dirs, journals := f.workspaceEntries(t); dirs != 1 || journals != 1 {
		t.Fatal("retained evidence deleted")
	}
	if err := os.Remove(unknown); err != nil {
		t.Fatal(err)
	}
	if err := f.manager.ReleaseUncommitted(ctx, w.Journal); err != nil {
		t.Fatal(err)
	}
	if dirs, journals := f.workspaceEntries(t); dirs != 0 || journals != 0 {
		t.Fatal("self-prepared workspace not released")
	}
	if err := f.manager.ReleaseUncommitted(ctx, w.Journal); !errors.Is(err, workspace.ErrReconcile) {
		t.Fatal("double release accepted")
	}
	// A released ID leaves room for new work; startup inventory stays consistent.
	if err := f.manager.VerifyStartup(ctx, nil); err != nil {
		t.Fatal("released workspace left startup evidence")
	}
}

func TestCreateSessionErrorsMapToContract(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
		retry  string
	}{
		{workspace.ErrNotFound, 404, "not_found", ""},
		{storage.ErrRestartNotInterrupted, 409, "restart_not_interrupted", ""},
		{workspace.ErrCorpusUnavailable, 409, "corpus_unavailable", ""},
		{storage.ErrIdempotencyConflict, 409, "idempotency_conflict", ""},
		{storage.ErrInProgress, 409, "idempotency_in_progress", "1"},
		{workspace.ErrQuota, 429, "quota_exceeded", "5"},
		{workspace.ErrBusy, 503, "service_unavailable", "1"},
		{errors.New("INTERNAL_SENTINEL"), 503, "service_unavailable", "1"},
		{workspace.ErrReconcile, 500, "internal_error", ""},
	} {
		rec := httptest.NewRecorder()
		writeCreateError(rec, tc.err)
		assertAPIError(t, rec, tc.status)
		var envelope errorEnvelope
		json.Unmarshal(rec.Body.Bytes(), &envelope)
		if envelope.Error.Code != tc.code || rec.Header().Get("Retry-After") != tc.retry || strings.Contains(rec.Body.String(), "INTERNAL_") {
			t.Fatalf("%v: code=%s retry=%q", tc.err, envelope.Error.Code, rec.Header().Get("Retry-After"))
		}
	}
}
