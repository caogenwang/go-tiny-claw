package session

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
)

func readyFixture(t *testing.T) (*Manager, *Workspace) {
	t.Helper()
	catalog, err := NewCatalog(nil)
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewManager(testRoots(t), catalog, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	w, err := m.Prepare(context.Background(), ownerA, "")
	if err != nil {
		t.Fatal(err)
	}
	return m, w
}

func TestReadyWorkspaceRequiresDurableConfirmationWithoutCreationLock(t *testing.T) {
	m, w := readyFixture(t)
	if _, err := m.ReadyWorkspace(context.Background(), w.Journal); !errors.Is(err, ErrReconcile) {
		t.Fatal(err)
	}
	if err := m.Confirm(w.Journal.ID); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock() // A concurrent preparation must not block this bounded check.
	ready, err := m.ReadyWorkspace(context.Background(), w.Journal)
	m.mu.Unlock()
	if err != nil || ready.WorkDir != w.WorkDir || !ready.Journal.Ready {
		t.Fatal("ready evidence rejected", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.ReadyWorkspace(ctx, w.Journal); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	m.Close()
	if _, err := m.ReadyWorkspace(context.Background(), w.Journal); err == nil {
		t.Fatal("closed manager authorized")
	}
}

func TestReadyWorkspaceRejectsChangedPrivateEvidenceWithoutCleanup(t *testing.T) {
	for _, mode := range []string{"owner", "manager", "token", "source", "marker", "disk journal", "public journal", "public files", "files link", "manager identity", "root link"} {
		t.Run(mode, func(t *testing.T) {
			m, w := readyFixture(t)
			if err := m.Confirm(w.Journal.ID); err != nil {
				t.Fatal(err)
			}
			expected := w.Journal
			journal := filepath.Join(m.roots.State, m.journalName(w.Journal.ID))
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			switch mode {
			case "owner":
				expected.Owner = ownerB
			case "manager":
				expected.Manager = "foreign"
			case "token":
				expected.Token = "invalid"
			case "source":
				expected.CorpusVersion = "unexpected"
			case "marker":
				must(os.WriteFile(filepath.Join(m.container(expected.ID), ".owner"), []byte("foreign"), 0600))
			case "disk journal":
				changed := m.journals[expected.ID]
				changed.Owner = ownerB
				raw, _ := json.Marshal(changed)
				must(os.WriteFile(journal, raw, 0600))
			case "public journal":
				must(os.Chmod(journal, 0644))
			case "public files":
				must(os.Chmod(w.WorkDir, 0755))
			case "files link":
				other := filepath.Join(m.container(expected.ID), "other")
				must(os.Rename(w.WorkDir, other))
				must(os.Symlink(other, w.WorkDir))
			case "manager identity":
				must(os.WriteFile(filepath.Join(m.roots.State, "workspace-manager.owner"), []byte("foreign"), 0600))
			case "root link":
				other := m.roots.Workspaces + "-moved"
				must(os.Rename(m.roots.Workspaces, other))
				must(os.Symlink(other, m.roots.Workspaces))
			}
			if _, err := m.ReadyWorkspace(context.Background(), expected); err == nil {
				t.Fatal("changed evidence accepted")
			}
			if _, err := os.Lstat(journal); err != nil {
				t.Fatal("authorization removed evidence")
			}
		})
	}
}

func TestReadyWorkspaceUsesCurrentGrantsAndPinnedSource(t *testing.T) {
	roots := testRoots(t)
	dir := snapshot(t, roots, map[string]string{"safe.txt": "approved fixture"})
	catalog := testCatalog(t, dir, ownerA)
	m, err := NewManager(roots, catalog, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	w, err := m.Prepare(context.Background(), ownerA, "c_fixture001")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Confirm(w.Journal.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ReadyWorkspace(context.Background(), w.Journal); err != nil {
		t.Fatal(err)
	}
	if err := catalog.SetReaders(w.Journal.CorpusID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ReadyWorkspace(context.Background(), w.Journal); !errors.Is(err, ErrNotFound) {
		t.Fatal("revoked grant survived", err)
	}
	if err := catalog.SetReaders(w.Journal.CorpusID, []auth.Principal{ownerA}); err != nil {
		t.Fatal(err)
	}
	for _, version := range []bool{true, false} {
		bad := w.Journal
		if version {
			bad.CorpusVersion = "changed"
		} else {
			bad.CorpusSHA256 = "changed"
		}
		if _, err := m.ReadyWorkspace(context.Background(), bad); !errors.Is(err, ErrCorpusUnavailable) {
			t.Fatal("changed content identity accepted", err)
		}
	}
}

func TestCatalogConcurrentGrantUpdatesAreDetachedAndKeepContent(t *testing.T) {
	catalog, err := NewCatalog([]Corpus{{ID: "c_fixture001", Name: "fixture", Version: "v1", Directory: "v1", SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Readers: []auth.Principal{ownerA}}})
	if err != nil {
		t.Fatal(err)
	}
	readers := []auth.Principal{ownerA}
	if err := catalog.SetReaders("c_fixture001", readers); err != nil {
		t.Fatal(err)
	}
	readers[0] = ownerB
	item, err := catalog.Authorized(ownerA, "c_fixture001")
	if err != nil {
		t.Fatal("caller mutated catalog", err)
	}
	item.Readers[0] = ownerB
	if _, err := catalog.Authorized(ownerA, item.ID); err != nil {
		t.Fatal("returned slice mutated catalog", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				if err := catalog.SetReaders(item.ID, []auth.Principal{ownerA}); err != nil {
					t.Error(err)
				}
				catalog.List(ownerA)
				if current, err := catalog.Authorized(ownerA, item.ID); err != nil || current.Version != item.Version || current.SHA256 != item.SHA256 {
					t.Error("content changed", err)
				}
			}
		}()
	}
	wg.Wait()
	if err := catalog.SetReaders(item.ID, []auth.Principal{{}}); err == nil {
		t.Fatal("invalid grant accepted")
	}
	if err := catalog.SetReaders("c_missing00", nil); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestTraceDirectoryRequiresSeparateEmptyPrivateRunDirectory(t *testing.T) {
	for _, mode := range []string{"valid", "missing", "populated", "public", "symlink", "state", "workspace", "corpus", "ancestor", "invalid run"} {
		t.Run(mode, func(t *testing.T) {
			m, _ := readyFixture(t)
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(base, "trace")
			if err := os.Mkdir(root, 0700); err != nil {
				t.Fatal(err)
			}
			rid := "r_fixture001"
			switch mode {
			case "state":
				root = m.roots.State
			case "workspace":
				root = m.roots.Workspaces
			case "corpus":
				root = m.roots.Corpora
			case "ancestor":
				root = filepath.Dir(m.roots.State)
			case "invalid run":
				rid = "../escape"
			}
			name := filepath.Join(root, rid)
			if mode != "missing" && mode != "invalid run" {
				if err := os.Mkdir(name, 0700); err != nil {
					t.Fatal(err)
				}
			}
			switch mode {
			case "populated":
				if err := os.WriteFile(filepath.Join(name, "artifact"), []byte("retain"), 0600); err != nil {
					t.Fatal(err)
				}
			case "public":
				if err := os.Chmod(name, 0755); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Rename(name, name+"-other"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(name+"-other", name); err != nil {
					t.Fatal(err)
				}
			}
			got, err := m.TraceDirectory(context.Background(), root, rid)
			if mode == "valid" {
				if err != nil || got != name {
					t.Fatal(err)
				}
			} else if err == nil || got != "" {
				t.Fatal("unsafe trace selected")
			}
		})
	}
}
