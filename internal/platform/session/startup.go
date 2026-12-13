package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Join cancels preparation and actually joins the filesystem transition mutex.
// Keep the Manager alive through Executor/TraceAllocator cleanup first: stopping
// it earlier would invalidate an in-flight artifact Seal. Close alone is not ACK.
func (m *Manager) Join() error {
	if m == nil {
		return nil
	}
	if err := m.Close(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return nil
}

// ReleaseUncommitted removes a workspace THIS process prepared, and only after
// the caller durably deleted the pending PostgreSQL reservation so it can never
// commit. Ready, unknown or changed journals, replaced containers, unexpected
// entries and marker mismatches are retained for investigation, never adopted.
func (m *Manager) ReleaseUncommitted(ctx context.Context, j Journal) error {
	if m == nil || ctx == nil {
		return ErrReconcile
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped.Load() {
		return ErrBusy
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cached, ok := m.journals[j.ID]
	if !ok || cached != j || cached.Ready {
		return ErrReconcile
	}
	container := m.container(j.ID)
	if !directoryMissing(container) {
		if err := m.checkMarker(j); err != nil {
			return err
		}
		entries, err := traceEntries(container, 2)
		if err != nil {
			return ErrReconcile
		}
		for _, e := range entries {
			if e.Name() != ".owner" && e.Name() != "files" {
				return ErrReconcile
			}
		}
		if err := os.RemoveAll(container); err != nil {
			return errors.Join(err, ErrReconcile)
		}
		if err := syncDirectory(m.roots.Workspaces); err != nil {
			return errors.Join(err, ErrReconcile)
		}
	}
	if err := os.Remove(filepath.Join(m.roots.State, m.journalName(j.ID))); err != nil {
		return errors.Join(err, ErrReconcile)
	}
	delete(m.journals, j.ID)
	if err := syncDirectory(m.roots.State); err != nil {
		return errors.Join(err, ErrReconcile)
	}
	return nil
}

// RemoveCommitted removes one database-authorized Ready workspace. The database
// deletion intent stores the pre-Confirm journal, so Ready is deliberately
// ignored when comparing the filesystem journal. Each local artifact is removed
// only after its ownership evidence is checked. A missing artifact is a
// recoverable crash window when the other artifact still proves the same request.
func (m *Manager) RemoveCommitted(ctx context.Context, requested Journal) error {
	if m == nil || ctx == nil || !ValidSessionID(requested.ID) || !requested.Owner.Valid() || requested.Manager != m.managerID || len(requested.Token) != 43 {
		return ErrReconcile
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped.Load() {
		return ErrBusy
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cached, cachedOK := m.journals[requested.ID]
	journalPath := filepath.Join(m.roots.State, m.journalName(requested.ID))
	containerPath := m.container(requested.ID)
	journalMissing := directoryMissing(journalPath)
	containerMissing := directoryMissing(containerPath)
	if cachedOK && !sameJournalIgnoringReady(requested, cached) {
		return ErrReconcile
	}
	if journalMissing && containerMissing {
		delete(m.journals, requested.ID)
		return nil
	}

	if !journalMissing {
		disk, err := readJournal(journalPath)
		if err != nil || !sameJournalIgnoringReady(requested, disk) || (cachedOK && !sameJournalIgnoringReady(cached, disk)) {
			return ErrReconcile
		}
	}

	if !containerMissing {
		if err := removeCommittedContainer(m.roots.Workspaces, requested); err != nil {
			return err
		}
		if err := syncDirectory(m.roots.Workspaces); err != nil {
			return errors.Join(err, ErrReconcile)
		}
	}
	if !journalMissing {
		if err := os.Remove(journalPath); err != nil {
			return errors.Join(err, ErrReconcile)
		}
		if err := syncDirectory(m.roots.State); err != nil {
			return errors.Join(err, ErrReconcile)
		}
	}
	delete(m.journals, requested.ID)
	return nil
}

func sameJournalIgnoringReady(a, b Journal) bool {
	a.Ready, b.Ready = false, false
	return a == b
}

func readJournal(name string) (Journal, error) {
	raw, err := privateRead(name)
	if err != nil {
		return Journal{}, err
	}
	var journal Journal
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&journal); err != nil || dec.Decode(new(any)) != io.EOF {
		return Journal{}, ErrReconcile
	}
	return journal, nil
}

// removeCommittedContainer deletes only the two directories and marker created
// by Prepare. os.Root keeps every removal below the validated workspace root,
// and Root.Remove removes directories only when they are still empty. This avoids
// recursive deletion if contents change between inspection and removal.
func removeCommittedContainer(workspaces string, requested Journal) (err error) {
	parent, err := os.OpenRoot(workspaces)
	if err != nil {
		return errors.Join(err, ErrReconcile)
	}
	defer func() { err = errors.Join(err, parent.Close()) }()
	rootInfo, err := parent.Stat(".")
	if err != nil {
		return errors.Join(err, ErrReconcile)
	}
	expectedInfo, err := os.Lstat(workspaces)
	if err != nil || !os.SameFile(rootInfo, expectedInfo) {
		return ErrReconcile
	}
	container, err := openTraceChild(parent, requested.ID)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, container.Close()) }()
	marker, err := readTracePrivate(container, ".owner")
	if err != nil || string(marker) != requested.Manager+":"+requested.Token {
		return ErrReconcile
	}
	files, err := openTraceChild(container, "files")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, files.Close()) }()
	fileEntries, err := rootEntries(files, 0)
	if err != nil || len(fileEntries) != 0 {
		return ErrReconcile
	}
	containerEntries, err := rootEntries(container, 2)
	if err != nil || len(containerEntries) != 2 {
		return ErrReconcile
	}
	for _, entry := range containerEntries {
		if entry.Name() != ".owner" && entry.Name() != "files" {
			return ErrReconcile
		}
	}
	if err := container.Remove("files"); err != nil {
		return errors.Join(err, ErrReconcile)
	}
	if err := container.Remove(".owner"); err != nil {
		return errors.Join(err, ErrReconcile)
	}
	if err := parent.Remove(requested.ID); err != nil {
		return errors.Join(err, ErrReconcile)
	}
	return nil
}

func rootEntries(root *os.Root, max int) ([]os.DirEntry, error) {
	file, err := root.Open(".")
	if err != nil {
		return nil, ErrReconcile
	}
	entries, readErr := file.ReadDir(max + 1)
	closeErr := file.Close()
	if (readErr != nil && !errors.Is(readErr, io.EOF)) || closeErr != nil || len(entries) > max {
		return nil, ErrReconcile
	}
	return entries, nil
}

// VerifyStartup runs ONLY under the outer single-instance permit, before workers
// or requests. expected is a complete, committed DB inventory, not a callback
// that treats a query failure as absence. It never deletes or adopts a directory.
// A missing DB row, unknown resource or unresolved intent requires investigation.
// Current grants are checked on execution, not used to erase revoked sessions.
func (m *Manager) VerifyStartup(ctx context.Context, expected []Workspace) error {
	if m == nil || ctx == nil {
		return ErrReconcile
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped.Load() || len(expected) > m.limits.MaxWorkspaces || len(expected) != len(m.journals) {
		return ErrReconcile
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	roots, err := ValidateRoots(m.roots)
	if err != nil || roots != m.roots {
		return ErrReconcile
	}
	identity, err := privateRead(filepath.Join(m.roots.State, "workspace-manager.owner"))
	if err != nil || string(identity) != m.managerID {
		return ErrReconcile
	}
	seen := make(map[string]bool, len(expected))
	var confirm []string
	for _, w := range expected {
		if err := ctx.Err(); err != nil {
			return err
		}
		j := w.Journal
		if !ValidSessionID(j.ID) || !j.Owner.Valid() || j.Manager != m.managerID || len(j.Token) != 43 || seen[j.ID] || w.WorkDir != filepath.Join(m.container(j.ID), "files") {
			return ErrReconcile
		}
		seen[j.ID] = true
		cached, exists := m.journals[j.ID]
		if !exists {
			return ErrReconcile
		}
		raw, err := privateRead(filepath.Join(m.roots.State, m.journalName(j.ID)))
		if err != nil {
			return ErrReconcile
		}
		var disk Journal
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if dec.Decode(&disk) != nil || dec.Decode(new(any)) != io.EOF || disk != cached {
			return ErrReconcile
		}
		j.Ready = disk.Ready
		if j != disk || m.checkMarker(disk) != nil {
			return ErrReconcile
		}
		for _, name := range []string{m.container(j.ID), w.WorkDir} {
			info, err := os.Lstat(name)
			if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
				return ErrReconcile
			}
		}
		entries, err := traceEntries(m.container(j.ID), 2)
		if err != nil || len(entries) != 2 {
			return ErrReconcile
		}
		for _, e := range entries {
			if e.Name() != ".owner" && e.Name() != "files" {
				return ErrReconcile
			}
		}
		if !disk.Ready {
			confirm = append(confirm, j.ID)
		}
	}
	entries, err := traceEntries(m.roots.Workspaces, m.limits.MaxWorkspaces)
	if err != nil || len(entries) != len(seen) {
		return ErrReconcile
	}
	for _, e := range entries {
		if !seen[e.Name()] {
			return ErrReconcile
		}
	}
	state, err := traceEntries(m.roots.State, m.limits.MaxWorkspaces+32)
	if err != nil {
		return ErrReconcile
	}
	for _, entry := range state {
		if strings.HasPrefix(entry.Name(), "workspace-") && entry.Name() != "workspace-manager.owner" {
			id := strings.TrimSuffix(strings.TrimPrefix(entry.Name(), "workspace-"), ".json")
			if !seen[id] || entry.Name() != m.journalName(id) {
				return ErrReconcile
			}
		}
		if strings.HasPrefix(entry.Name(), "journal-") && strings.HasSuffix(entry.Name(), ".tmp") {
			return ErrReconcile // Unconfirmed journal replacement, never delete it.
		}
	}
	// Only after the complete DB <-> filesystem inventory matches may a known
	// committed creation be confirmed. No runtime Reconcile or recursive removal.
	for _, id := range confirm {
		if err := ctx.Err(); err != nil {
			return err
		}
		if m.stopped.Load() {
			return ErrBusy
		}
		if err := m.confirmLocked(id); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.stopped.Load() {
		return ErrBusy
	}
	return nil
}
