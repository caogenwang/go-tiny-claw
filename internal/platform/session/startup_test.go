package session

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestWorkspaceStartupManagerBoundsAllStateEntries(t *testing.T) {
	roots := testRoots(t)
	catalog, _ := NewCatalog(nil)
	limits := DefaultLimits()
	limits.MaxWorkspaces = 1
	// Include the manager marker in the allowed total; construction must reject
	// the extra entry even though none of these files is a workspace journal.
	for i := 0; i < limits.MaxWorkspaces+32; i++ {
		name := filepath.Join(roots.State, "unrelated-test-"+strconv.Itoa(i))
		if err := os.WriteFile(name, []byte("test-owned evidence"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	m, err := NewManager(roots, catalog, limits)
	if m != nil {
		m.Join()
		t.Fatal("unbounded state inventory accepted")
	}
	if !errors.Is(err, ErrReconcile) {
		t.Fatal("state inventory limit did not reject startup")
	}
	for i := 0; i < limits.MaxWorkspaces+32; i++ {
		if _, err := os.Stat(filepath.Join(roots.State, "unrelated-test-"+strconv.Itoa(i))); err != nil {
			t.Fatal("unrelated state evidence was removed")
		}
	}
}

func TestRemoveCommittedUsesDiskJournalAndRemovesOnlyEmptyOwnedWorkspace(t *testing.T) {
	for _, mode := range []string{"normal", "missing_container", "missing_journal", "unknown_file", "unknown_nested"} {
		t.Run(mode, func(t *testing.T) {
			roots := testRoots(t)
			catalog, _ := NewCatalog(nil)
			m, err := NewManager(roots, catalog, DefaultLimits())
			if err != nil {
				t.Fatal(err)
			}
			defer m.Join()
			w, err := m.Prepare(context.Background(), ownerA, "")
			if err != nil {
				t.Fatal(err)
			}
			if err := m.Confirm(w.Journal.ID); err != nil {
				t.Fatal(err)
			}
			journalPath := filepath.Join(roots.State, m.journalName(w.Journal.ID))
			container := m.container(w.Journal.ID)
			switch mode {
			case "missing_container":
				if err := os.Remove(filepath.Join(container, "files")); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(filepath.Join(container, ".owner")); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(container); err != nil {
					t.Fatal(err)
				}
			case "missing_journal":
				if err := os.Remove(journalPath); err != nil {
					t.Fatal(err)
				}
			case "unknown_file":
				if err := os.WriteFile(filepath.Join(container, "unexpected"), []byte("retain me"), 0600); err != nil {
					t.Fatal(err)
				}
			case "unknown_nested":
				if err := os.WriteFile(filepath.Join(container, "files", "unexpected"), []byte("retain me"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			err = m.RemoveCommitted(context.Background(), w.Journal)
			if mode == "unknown_file" || mode == "unknown_nested" {
				if !errors.Is(err, ErrReconcile) {
					t.Fatalf("unknown content accepted: %v", err)
				}
				if _, statErr := os.Lstat(container); statErr != nil {
					t.Fatal("workspace with unknown content was removed")
				}
				if _, statErr := os.Lstat(journalPath); statErr != nil {
					t.Fatal("journal evidence was removed")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, statErr := os.Lstat(container); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("workspace remains after removal: %v", statErr)
			}
			if _, statErr := os.Lstat(journalPath); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("journal remains after removal: %v", statErr)
			}
			if _, ok := m.journals[w.Journal.ID]; ok {
				t.Fatal("removed workspace remains in cache")
			}
		})
	}
}

func TestRemoveCommittedRejectsCachedDriftWhenArtifactsAreAlreadyGone(t *testing.T) {
	roots := testRoots(t)
	catalog, _ := NewCatalog(nil)
	m, err := NewManager(roots, catalog, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Join()
	w, err := m.Prepare(context.Background(), ownerA, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Confirm(w.Journal.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(roots.State, m.journalName(w.Journal.ID))); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(m.container(w.Journal.ID), "files")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(m.container(w.Journal.ID), ".owner")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(m.container(w.Journal.ID)); err != nil {
		t.Fatal(err)
	}
	requested := w.Journal
	requested.Owner = ownerB
	if err := m.RemoveCommitted(context.Background(), requested); !errors.Is(err, ErrReconcile) {
		t.Fatalf("cached drift was accepted after both artifacts disappeared: %v", err)
	}
	if _, ok := m.journals[w.Journal.ID]; !ok {
		t.Fatal("cached journal was discarded after uncertain request")
	}
}

func TestRemoveCommittedRecoversAcrossManagerRestart(t *testing.T) {
	roots := testRoots(t)
	catalog, _ := NewCatalog(nil)
	first, err := NewManager(roots, catalog, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	w, err := first.Prepare(context.Background(), ownerA, "")
	if err != nil {
		first.Join()
		t.Fatal(err)
	}
	if err := first.Confirm(w.Journal.ID); err != nil {
		first.Join()
		t.Fatal(err)
	}
	journalPath := filepath.Join(roots.State, first.journalName(w.Journal.ID))
	if err := os.Remove(journalPath); err != nil {
		first.Join()
		t.Fatal(err)
	}
	if err := first.Join(); err != nil {
		t.Fatal(err)
	}

	second, err := NewManager(roots, catalog, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer second.Join()
	if err := second.RemoveCommitted(context.Background(), w.Journal); err != nil {
		t.Fatalf("restart did not recover journal-before-container crash window: %v", err)
	}
	if _, err := os.Lstat(second.container(w.Journal.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("workspace remains after restart recovery: %v", err)
	}
}

func TestRemoveCommittedRejectsDiskJournalDrift(t *testing.T) {
	roots := testRoots(t)
	catalog, _ := NewCatalog(nil)
	m, err := NewManager(roots, catalog, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Join()
	w, err := m.Prepare(context.Background(), ownerA, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Confirm(w.Journal.ID); err != nil {
		t.Fatal(err)
	}
	journalPath := filepath.Join(roots.State, m.journalName(w.Journal.ID))
	var disk Journal
	raw, err := os.ReadFile(journalPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &disk); err != nil {
		t.Fatal(err)
	}
	disk.Token = "drifted-token-that-is-not-authorized-by-cache"
	drifted, err := json.Marshal(disk)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journalPath, drifted, 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.RemoveCommitted(context.Background(), w.Journal); !errors.Is(err, ErrReconcile) {
		t.Fatalf("disk journal drift accepted: %v", err)
	}
	if _, err := os.Lstat(m.container(w.Journal.ID)); err != nil {
		t.Fatal("workspace evidence was removed after journal drift")
	}
	if _, err := os.Lstat(journalPath); err != nil {
		t.Fatal("drifted journal evidence was removed")
	}
}

func TestWorkspaceStartupConfirmsOnlyCompleteCommittedInventory(t *testing.T) {
	roots := testRoots(t)
	catalog, _ := NewCatalog(nil)
	m, err := NewManager(roots, catalog, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Join()
	w, err := m.Prepare(context.Background(), ownerA, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.ReadyWorkspace(context.Background(), w.Journal); err == nil {
		t.Fatal("unconfirmed workspace was ready")
	}
	if err := m.VerifyStartup(context.Background(), []Workspace{*w}); err != nil {
		t.Fatal(err)
	}
	ready, err := m.ReadyWorkspace(context.Background(), w.Journal)
	if err != nil || ready.WorkDir != w.WorkDir || !ready.Journal.Ready {
		t.Fatal("committed resource not confirmed")
	}
	if err := m.VerifyStartup(context.Background(), []Workspace{*w}); err != nil {
		t.Fatal("reverification failed")
	}
}

func TestWorkspaceStartupRejectsUnknownEvidenceWithoutDeletion(t *testing.T) {
	for _, mode := range []string{"absent_db", "duplicate", "foreign", "wrong_path", "unknown_directory", "unknown_file", "marker_changed", "pending_intent", "journal_temp", "late_journal", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			roots := testRoots(t)
			catalog, _ := NewCatalog(nil)
			m, err := NewManager(roots, catalog, DefaultLimits())
			if err != nil {
				t.Fatal(err)
			}
			defer m.Join()
			w, err := m.Prepare(context.Background(), ownerA, "")
			if err != nil {
				t.Fatal(err)
			}
			expected := []Workspace{*w}
			ctx := context.Background()
			unknown := ""
			switch mode {
			case "absent_db":
				expected = nil
			case "duplicate":
				expected = append(expected, *w)
			case "foreign":
				expected[0].Journal.Owner = ownerB
			case "wrong_path":
				expected[0].WorkDir = roots.Corpora
			case "unknown_directory":
				unknown = filepath.Join(roots.Workspaces, "unmanaged")
				if err := os.Mkdir(unknown, 0700); err != nil {
					t.Fatal(err)
				}
			case "unknown_file":
				unknown = filepath.Join(m.container(w.Journal.ID), "unmanaged.txt")
				if err := os.WriteFile(unknown, []byte("test-owned unknown resource"), 0600); err != nil {
					t.Fatal(err)
				}
			case "marker_changed":
				if err := os.WriteFile(filepath.Join(m.container(w.Journal.ID), ".owner"), []byte("changed-test-marker"), 0600); err != nil {
					t.Fatal(err)
				}
			case "pending_intent":
				// Simulate crash before mkdir without deleting any directory: append
				// an additional test-owned intent which has no DB or filesystem entry.
				j := w.Journal
				j.ID = "s_missing001"
				m.journals[j.ID] = j
				unknown = filepath.Join(roots.State, m.journalName(j.ID))
				raw, _ := json.Marshal(j)
				if err := os.WriteFile(unknown, raw, 0600); err != nil {
					t.Fatal(err)
				}
			case "journal_temp":
				unknown = filepath.Join(roots.State, "journal-test.tmp")
				if err := os.WriteFile(unknown, []byte("test-only"), 0600); err != nil {
					t.Fatal(err)
				}
			case "late_journal":
				unknown = filepath.Join(roots.State, "workspace-s_missing001.json")
				if err := os.WriteFile(unknown, []byte("test-only"), 0600); err != nil {
					t.Fatal(err)
				}
			case "canceled":
				c, cancel := context.WithCancel(ctx)
				cancel()
				ctx = c
			}
			if err := m.VerifyStartup(ctx, expected); err == nil {
				t.Fatal("uncertain inventory accepted")
			}
			if _, err := os.Stat(w.WorkDir); err != nil {
				t.Fatal("existing workspace deleted")
			}
			if unknown != "" {
				if _, err := os.Lstat(unknown); err != nil {
					t.Fatal("unknown evidence deleted")
				}
			}
			if m.journals[w.Journal.ID].Ready {
				t.Fatal("partial inventory caused confirmation")
			}
		})
	}
}

func TestWorkspaceJoinCancelsButWaitsForActualTransition(t *testing.T) {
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
	m.mu.Lock() // Explicit filesystem operation barrier, not an actual stuck disk.
	done := make(chan error, 1)
	go func() { done <- m.Join() }()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		m.mu.Unlock()
		t.Fatal("join did not cancel preparation")
	}
	select {
	case <-done:
		m.mu.Unlock()
		t.Fatal("cancellation used as join ACK")
	default:
	}
	m.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := m.Confirm("s_missing001"); !errors.Is(err, ErrBusy) {
		t.Fatal("Confirm admitted after join")
	}
	if _, err := m.Prepare(context.Background(), ownerA, ""); !errors.Is(err, ErrBusy) {
		t.Fatal("Prepare admitted after join")
	}
}

func TestReadToolCloseFaultJoinsBothResourcesBeforeReturn(t *testing.T) {
	for _, mode := range []string{"file_error", "root_error", "file_barrier"} {
		t.Run(mode, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "files")
			if err := os.Mkdir(root, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "fixture.txt"), []byte("synthetic content"), 0600); err != nil {
				t.Fatal(err)
			}
			faults, fileClosed, rootClosed := 0, false, false
			tool := NewReadToolWithCloseFault(root, func(err error) {
				if !errors.Is(err, ErrReadCloseUnconfirmed) {
					t.Error("unsafe close error")
				}
				faults++
			})
			entered, release := make(chan struct{}), make(chan struct{})
			tool.closeFile = func(f *os.File) error {
				if mode == "file_barrier" {
					close(entered)
					<-release
				}
				err := f.Close()
				fileClosed = true
				if mode == "file_error" {
					return errors.Join(err, errors.New("synthetic raw close error"))
				}
				return err
			}
			tool.closeRoot = func(r *os.Root) error {
				err := r.Close()
				rootClosed = true
				if mode == "root_error" {
					return errors.Join(err, errors.New("synthetic raw root error"))
				}
				return err
			}
			type result struct {
				output string
				err    error
			}
			done := make(chan result, 1)
			go func() {
				output, err := tool.Execute(context.Background(), json.RawMessage(`{"path":"fixture.txt"}`))
				done <- result{output, err}
			}()
			if mode == "file_barrier" {
				select {
				case <-entered:
				case <-time.After(time.Second):
					close(release)
					t.Fatal("close barrier missing")
				}
				select {
				case <-done:
					close(release)
					t.Fatal("read returned before file Close")
				default:
				}
				close(release)
			}
			got := <-done
			if !fileClosed || !rootClosed {
				t.Fatal("read did not join both closes")
			}
			if mode == "file_barrier" {
				if got.err != nil || faults != 0 || got.output != "synthetic content" {
					t.Fatal("confirmed read changed")
				}
			} else if !errors.Is(got.err, ErrReadCloseUnconfirmed) || faults != 1 || got.output != "" {
				t.Fatal("unconfirmed close published content or missed fault")
			}
		})
	}
}
