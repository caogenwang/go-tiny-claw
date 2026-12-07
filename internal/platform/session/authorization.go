package session

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
)

// ReadyWorkspace rechecks current grants and private filesystem evidence. It
// neither takes the long creation mutex nor reads the mutable journals map;
// atomic journal replacement is the confirmation boundary. No repair or cleanup
// is allowed here. The caller supplies the immutable PostgreSQL journal.
func (m *Manager) ReadyWorkspace(ctx context.Context, expected Journal) (*Workspace, error) {
	if ctx == nil {
		return nil, ErrReconcile
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m == nil || m.stopped.Load() || !ValidSessionID(expected.ID) || !expected.Owner.Valid() || expected.Manager != m.managerID || len(expected.Token) != 43 {
		return nil, ErrReconcile
	}
	roots, err := ValidateRoots(m.roots)
	if err != nil || roots != m.roots {
		return nil, ErrReconcile
	}
	identity, err := privateRead(filepath.Join(m.roots.State, "workspace-manager.owner"))
	if err != nil || string(identity) != m.managerID {
		return nil, ErrReconcile
	}
	if expected.CorpusID == "" {
		if expected.CorpusVersion != "" || expected.CorpusSHA256 != "" {
			return nil, ErrReconcile
		}
	} else {
		corpus, err := m.catalog.Authorized(expected.Owner, expected.CorpusID)
		if err != nil {
			return nil, err
		}
		if corpus.Version != expected.CorpusVersion || corpus.SHA256 != expected.CorpusSHA256 {
			return nil, ErrCorpusUnavailable
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := privateRead(filepath.Join(m.roots.State, m.journalName(expected.ID)))
	if err != nil {
		return nil, ErrReconcile
	}
	var current Journal
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&current) != nil || dec.Decode(new(any)) != io.EOF || !current.Ready {
		return nil, ErrReconcile
	}
	expected.Ready = true // DB Ready is not the filesystem confirmation flag.
	if current != expected || m.checkMarker(current) != nil {
		return nil, ErrReconcile
	}
	workDir := filepath.Join(m.container(current.ID), "files")
	for _, name := range []string{m.container(current.ID), workDir} {
		info, err := os.Lstat(name)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
			return nil, ErrReconcile
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.stopped.Load() {
		return nil, ErrBusy
	}
	return &Workspace{Journal: current, WorkDir: workDir}, nil
}

// TraceDirectory selects an ALREADY prepared, empty, private run directory. It
// never creates/adopts/overwrites artifacts. Allocation, quotas and retention are
// prerequisites owned by the service lifecycle, not this authorization method.
func (m *Manager) TraceDirectory(ctx context.Context, root, runID string) (string, error) {
	if ctx == nil {
		return "", ErrReconcile
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if m == nil || m.stopped.Load() || !ValidRunID(runID) {
		return "", ErrReconcile
	}
	rootInfo, err := os.Lstat(root)
	if err != nil || !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		return "", ErrReconcile
	}
	traceRoot, err := canonicalDirectory(root, true)
	if err != nil {
		return "", ErrReconcile
	}
	for _, platform := range []string{m.roots.Corpora, m.roots.Workspaces, m.roots.State} {
		if !disjointDirectories(traceRoot, platform) {
			return "", ErrReconcile
		}
	}
	name := filepath.Join(traceRoot, runID)
	info, err := os.Lstat(name)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return "", ErrReconcile
	}
	f, err := os.Open(name)
	if err != nil {
		return "", ErrReconcile
	}
	after, statErr := f.Stat()
	entries, readErr := f.ReadDir(1)
	closeErr := f.Close()
	if statErr != nil || !os.SameFile(info, after) || len(entries) != 0 || readErr != io.EOF || closeErr != nil {
		return "", ErrReconcile
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return name, nil
}

func disjointDirectories(a, b string) bool {
	for _, pair := range [][2]string{{a, b}, {b, a}} {
		other, err := os.Stat(pair[1])
		if err != nil {
			return false
		}
		for dir := pair[0]; ; dir = filepath.Dir(dir) {
			info, err := os.Stat(dir)
			if err != nil || os.SameFile(info, other) {
				return false
			}
			if filepath.Dir(dir) == dir {
				break
			}
		}
	}
	return true
}
