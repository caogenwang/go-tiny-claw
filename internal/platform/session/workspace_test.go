package session

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
)

var ownerA = auth.Principal{TenantID: "tenant_a", UserID: "user_a"}
var ownerB = auth.Principal{TenantID: "tenant_b", UserID: "user_a"} // same user ID, different tenant

func testRoots(t *testing.T) Roots {
	t.Helper()
	base := t.TempDir()
	roots := Roots{Corpora: filepath.Join(base, "corpora"), Workspaces: filepath.Join(base, "workspaces"), State: filepath.Join(base, "state")}
	for _, dir := range []string{roots.Corpora, roots.Workspaces, roots.State} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	return roots
}

func snapshot(t *testing.T, roots Roots, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(roots.Corpora, "v1")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	freeze(t, dir)
	return dir
}

func freeze(t *testing.T, dir string) {
	t.Helper()
	if err := filepath.WalkDir(dir, func(name string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if entry.IsDir() {
			return os.Chmod(name, 0555)
		}
		return os.Chmod(name, 0444)
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = filepath.WalkDir(dir, func(name string, entry os.DirEntry, err error) error {
			if err == nil && entry.IsDir() {
				return os.Chmod(name, 0700)
			}
			return nil
		})
	})
}

func testCatalog(t *testing.T, dir string, readers ...auth.Principal) *Catalog {
	t.Helper()
	hash, err := Fingerprint(context.Background(), dir, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := NewCatalog([]Corpus{{ID: "c_fixture001", Name: "脱敏配置", Version: "v1", Directory: "v1", SHA256: hash, Readers: readers}})
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

func TestPrivateCopiesAndPinnedProvenance(t *testing.T) {
	roots := testRoots(t)
	dir := snapshot(t, roots, map[string]string{"config.txt": "published data", "nested/readme.md": "approved"})
	catalog := testCatalog(t, dir, ownerA, ownerB)
	m, err := NewManager(roots, catalog, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	first, err := m.Prepare(context.Background(), ownerA, "c_fixture001")
	if err != nil {
		t.Fatal(err)
	}
	second, err := m.Prepare(context.Background(), ownerA, "c_fixture001")
	if err != nil {
		t.Fatal(err)
	}
	third, err := m.Prepare(context.Background(), ownerB, "c_fixture001")
	if err != nil {
		t.Fatal(err)
	}
	if first.WorkDir == second.WorkDir || first.WorkDir == third.WorkDir || first.Journal.CorpusVersion != "v1" || first.Journal.CorpusSHA256 == "" {
		t.Fatal("shared workspace or lost provenance")
	}
	sourceInfo, _ := os.Stat(filepath.Join(dir, "config.txt"))
	copyInfo, _ := os.Stat(filepath.Join(first.WorkDir, "config.txt"))
	if os.SameFile(sourceInfo, copyInfo) || !singleLink(copyInfo) {
		t.Fatal("copy shares an inode")
	}
	if err := os.WriteFile(filepath.Join(first.WorkDir, "config.txt"), []byte("private change"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, other := range []string{dir, second.WorkDir, third.WorkDir} {
		data, err := os.ReadFile(filepath.Join(other, "config.txt"))
		if err != nil || string(data) != "published data" {
			t.Fatal("private copy mutated another workspace")
		}
	}
	empty, err := m.Prepare(context.Background(), ownerA, "")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(empty.WorkDir)
	if err != nil || len(entries) != 0 || empty.Journal.CorpusID != "" {
		t.Fatal("empty workspace not empty")
	}
	if _, err := m.Prepare(context.Background(), auth.Principal{TenantID: "other", UserID: "other"}, "c_fixture001"); !errors.Is(err, ErrNotFound) {
		t.Fatal("unauthorized corpus accepted")
	}
	// Mutation by the administrator does not silently upgrade an existing ID.
	if err := os.Chmod(filepath.Join(dir, "config.txt"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.txt"), []byte("modified source"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "config.txt"), 0444); err != nil {
		t.Fatal(err)
	}
	before := len(m.journals)
	if _, err := m.Prepare(context.Background(), ownerA, "c_fixture001"); !errors.Is(err, ErrCorpusUnavailable) {
		t.Fatal("modified snapshot accepted")
	}
	if len(m.journals) != before {
		t.Fatal("failed copy retained a reservation")
	}
}

func TestCorpusRefusesSecretsLinksAndLimits(t *testing.T) {
	for _, forbidden := range []string{".env", ".env.production", ".claw/sessions/other.jsonl", ".claw/traces/other.json", ".git/config", "credential.pem", "id_ed25519"} {
		t.Run(forbidden, func(t *testing.T) {
			roots := testRoots(t)
			dir := snapshot(t, roots, map[string]string{forbidden: "sentinel"})
			if _, err := Fingerprint(context.Background(), dir, DefaultLimits()); err == nil {
				t.Fatal("unreviewed platform/credential file admitted")
			}
		})
	}
	for _, hard := range []bool{false, true} {
		t.Run(map[bool]string{false: "symlink", true: "hardlink"}[hard], func(t *testing.T) {
			roots := testRoots(t)
			dir := filepath.Join(roots.Corpora, "v1")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			outside := filepath.Join(roots.State, "protected")
			if err := os.WriteFile(outside, []byte("private sentinel"), 0600); err != nil {
				t.Fatal(err)
			}
			var err error
			if hard {
				err = os.Link(outside, filepath.Join(dir, "alias"))
			} else {
				err = os.Symlink(outside, filepath.Join(dir, "alias"))
			}
			if err != nil {
				t.Fatal(err)
			}
			freeze(t, dir)
			if _, err := Fingerprint(context.Background(), dir, DefaultLimits()); err == nil {
				t.Fatal("link admitted")
			}
		})
	}
	roots := testRoots(t)
	dir := snapshot(t, roots, map[string]string{"a.txt": "12345", "b.txt": "67890", "nested/c.txt": "x"})
	for _, limits := range []Limits{
		{MaxEntries: 1, MaxFileBytes: 10, MaxWorkspaceBytes: 10, MaxManagedBytes: 100, MaxWorkspaces: 10},
		{MaxEntries: 10, MaxFileBytes: 4, MaxWorkspaceBytes: 10, MaxManagedBytes: 100, MaxWorkspaces: 10},
		{MaxEntries: 10, MaxFileBytes: 5, MaxWorkspaceBytes: 9, MaxManagedBytes: 100, MaxWorkspaces: 10},
	} {
		if _, err := Fingerprint(context.Background(), dir, limits); err == nil {
			t.Fatal("copy limit ignored")
		}
	}
}

func TestWorkspaceQuotaRootsAndCancellation(t *testing.T) {
	roots := testRoots(t)
	catalog, _ := NewCatalog(nil)
	limits := DefaultLimits()
	limits.MaxWorkspaces = 1
	m, err := NewManager(roots, catalog, limits)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.Prepare(ctx, ownerA, ""); !errors.Is(err, context.Canceled) || len(m.journals) != 0 {
		t.Fatal("canceled create allocated resources")
	}
	kept := filepath.Join(roots.Workspaces, "user-kept")
	if err := os.Mkdir(kept, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Prepare(context.Background(), ownerA, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Prepare(context.Background(), ownerA, ""); !errors.Is(err, ErrQuota) {
		t.Fatal("workspace count ignored")
	}
	if _, err := os.Stat(kept); err != nil {
		t.Fatal("existing directory removed")
	}
	if _, err := ValidateRoots(Roots{Corpora: roots.Corpora, Workspaces: roots.Workspaces, State: roots.Workspaces}); err == nil {
		t.Fatal("overlapping roots accepted")
	}
	alias := filepath.Join(filepath.Dir(roots.State), "state-alias")
	if err := os.Symlink(roots.Workspaces, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateRoots(Roots{Corpora: roots.Corpora, Workspaces: roots.Workspaces, State: alias}); err == nil {
		t.Fatal("aliased overlap accepted")
	}
	m.Close()
	if _, err := m.Prepare(context.Background(), ownerA, ""); !errors.Is(err, ErrBusy) {
		t.Fatal("closed manager created workspace")
	}
}

func TestManagedBytesReservationAndAuthorizationBeforeQuota(t *testing.T) {
	roots := testRoots(t)
	dir := snapshot(t, roots, map[string]string{"readme.txt": "approved"})
	catalog := testCatalog(t, dir, ownerA)
	limits := DefaultLimits()
	limits.MaxWorkspaces = 4
	limits.MaxManagedBytes = limits.MaxWorkspaceBytes
	m, err := NewManager(roots, catalog, limits)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	// Even an empty workspace reserves its full maximum logical allowance.
	if _, err := m.Prepare(context.Background(), ownerA, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Prepare(context.Background(), ownerA, ""); !errors.Is(err, ErrQuota) {
		t.Fatal("empty workspace bypassed managed byte reservation")
	}
	if _, err := m.Prepare(context.Background(), ownerB, "c_fixture001"); !errors.Is(err, ErrNotFound) {
		t.Fatal("quota exposed an inaccessible corpus")
	}
	if _, err := m.Prepare(context.Background(), ownerA, "c_missing001"); !errors.Is(err, ErrNotFound) {
		t.Fatal("quota changed missing corpus behavior")
	}
}

func TestCloseCancelsWithoutWaitingForCopyMutex(t *testing.T) {
	roots := testRoots(t)
	catalog, _ := NewCatalog(nil)
	m, err := NewManager(roots, catalog, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.cancelMu.Lock()
	m.cancel = cancel
	m.cancelMu.Unlock()
	m.mu.Lock() // simulate a preparation holding the filesystem mutex
	done := make(chan error, 1)
	go func() { done <- m.Close() }()
	var closeErr error
	select {
	case closeErr = <-done:
		m.mu.Unlock()
	case <-time.After(time.Second):
		m.mu.Unlock()
		<-done
		t.Fatal("shutdown waited for the copy mutex")
	}
	if closeErr != nil || !m.stopped.Load() || ctx.Err() != context.Canceled {
		t.Fatal("shutdown did not stop and cancel setup")
	}
}

func TestCreationJournalReconciliation(t *testing.T) {
	for _, scenario := range []string{"uncommitted", "intent-before-mkdir", "committed", "database-error", "marker-missing", "ready-missing-db"} {
		t.Run(scenario, func(t *testing.T) {
			roots := testRoots(t)
			catalog, _ := NewCatalog(nil)
			m, err := NewManager(roots, catalog, DefaultLimits())
			if err != nil {
				t.Fatal(err)
			}
			work, err := m.Prepare(context.Background(), ownerA, "")
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "ready-missing-db" {
				if err := m.Confirm(work.Journal.ID); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "marker-missing" {
				if err := os.Remove(filepath.Join(m.container(work.Journal.ID), ".owner")); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "intent-before-mkdir" {
				if err := os.RemoveAll(m.container(work.Journal.ID)); err != nil {
					t.Fatal(err)
				}
			}
			m.Close()
			restarted, err := NewManager(roots, catalog, DefaultLimits())
			if err != nil {
				t.Fatal(err)
			}
			err = restarted.Reconcile(context.Background(), func(_ context.Context, j Journal) (bool, error) {
				if j.Owner != ownerA || j.ID != work.Journal.ID {
					t.Fatal("lost journal ownership")
				}
				if scenario == "database-error" {
					return false, errors.New("database unavailable")
				}
				return scenario == "committed", nil
			})
			if scenario == "uncommitted" || scenario == "intent-before-mkdir" {
				if err != nil || !directoryMissing(filepath.Dir(work.WorkDir)) || len(restarted.journals) != 0 {
					t.Fatal("owned uncommitted workspace not compensated")
				}
			} else {
				if directoryMissing(filepath.Dir(work.WorkDir)) {
					t.Fatal("uncertain/committed resource deleted")
				}
				if scenario == "committed" && err != nil {
					t.Fatal(err)
				}
				if scenario != "committed" && err == nil {
					t.Fatal("uncertain recovery declared successful")
				}
			}
		})
	}
}
