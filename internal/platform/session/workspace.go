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
	"sync"
	"sync/atomic"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
)

type Roots struct {
	Corpora    string `json:"corpora"`
	Workspaces string `json:"workspaces"`
	State      string `json:"state"`
}

// Journal is filesystem creation evidence, NOT a session database or dialogue
// history. Step 4 reconciles it against the authoritative PostgreSQL transaction.
type Journal struct {
	ID            string         `json:"id"`
	Manager       string         `json:"manager"`
	Token         string         `json:"token"`
	Owner         auth.Principal `json:"owner"`
	CorpusID      string         `json:"corpus_id"`
	CorpusVersion string         `json:"corpus_version"`
	CorpusSHA256  string         `json:"corpus_sha256"`
	Ready         bool           `json:"ready"`
}

type Workspace struct {
	Journal Journal
	WorkDir string
}

type Manager struct {
	mu         sync.Mutex
	roots      Roots
	limits     Limits
	catalog    *Catalog
	managerID  string
	journals   map[string]Journal
	stopped    atomic.Bool
	traceBound atomic.Bool // Exactly one allocator per lifecycle Manager.
	cancelMu   sync.Mutex
	cancel     context.CancelFunc
}

func canonicalDirectory(name string, private bool) (string, error) {
	if !filepath.IsAbs(name) {
		return "", errors.New("platform roots must be absolute existing directories")
	}
	real, err := filepath.EvalSymlinks(name)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(real)
	if err != nil || !info.IsDir() {
		return "", errors.New("platform root is not a directory")
	}
	if private && info.Mode().Perm()&0077 != 0 {
		return "", errors.New("platform root must be private (0700)")
	}
	return filepath.Clean(real), nil
}

func ValidateRoots(roots Roots) (Roots, error) {
	var err error
	roots.Corpora, err = canonicalDirectory(roots.Corpora, false)
	if err != nil {
		return Roots{}, err
	}
	roots.Workspaces, err = canonicalDirectory(roots.Workspaces, true)
	if err != nil {
		return Roots{}, err
	}
	roots.State, err = canonicalDirectory(roots.State, true)
	if err != nil {
		return Roots{}, err
	}
	paths := []string{roots.Corpora, roots.Workspaces, roots.State}
	for i, a := range paths {
		for j, b := range paths {
			if i == j {
				continue
			}
			bInfo, err := os.Stat(b)
			if err != nil {
				return Roots{}, err
			}
			// Inode ancestry also catches case-insensitive filesystem aliases.
			for ancestor := a; ; ancestor = filepath.Dir(ancestor) {
				info, err := os.Stat(ancestor)
				if err != nil {
					return Roots{}, err
				}
				if os.SameFile(info, bInfo) {
					return Roots{}, errors.New("platform roots overlap")
				}
				if filepath.Dir(ancestor) == ancestor {
					break
				}
			}
		}
	}
	return roots, nil
}

func NewManager(roots Roots, catalog *Catalog, limits Limits) (*Manager, error) {
	if !limits.valid() || catalog == nil {
		return nil, errors.New("invalid workspace configuration")
	}
	roots, err := ValidateRoots(roots)
	if err != nil {
		return nil, err
	}
	m := &Manager{roots: roots, catalog: catalog, limits: limits, journals: make(map[string]Journal)}
	marker := filepath.Join(roots.State, "workspace-manager.owner")
	raw, err := privateRead(marker)
	if errors.Is(err, os.ErrNotExist) {
		m.managerID, err = auth.RandomToken()
		if err != nil {
			return nil, err
		}
		if err := exclusiveWrite(marker, []byte(m.managerID)); err != nil {
			return nil, err
		}
		if err := syncDirectory(roots.State); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	} else {
		m.managerID = string(raw)
		if len(m.managerID) != 43 || strings.ContainsAny(m.managerID, "/\\\n") {
			return nil, ErrReconcile
		}
	}
	// Bound ALL entries, not just accepted journals, before parsing. A directory
	// full of unrelated files must not cause an unbounded startup scan. The same
	// allowance is used by VerifyStartup; traceEntries joins/checks actual Close.
	// Unknown entries are never adopted, overwritten or deleted.
	entries, err := traceEntries(roots.State, limits.MaxWorkspaces+32)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "workspace-") || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		if len(m.journals) >= limits.MaxWorkspaces {
			return nil, ErrQuota
		}
		raw, err := privateRead(filepath.Join(roots.State, entry.Name()))
		if err != nil {
			return nil, err
		}
		var journal Journal
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&journal); err != nil {
			return nil, ErrReconcile
		}
		if dec.Decode(new(any)) != io.EOF || !ValidSessionID(journal.ID) || journal.Manager != m.managerID || len(journal.Token) != 43 || !journal.Owner.Valid() || entry.Name() != m.journalName(journal.ID) {
			return nil, ErrReconcile
		}
		m.journals[journal.ID] = journal
	}
	if int64(len(m.journals)) > limits.MaxManagedBytes/limits.MaxWorkspaceBytes {
		return nil, ErrQuota
	}
	return m, nil
}

func (m *Manager) journalName(id string) string { return "workspace-" + id + ".json" }
func (m *Manager) container(id string) string   { return filepath.Join(m.roots.Workspaces, id) }

func privateRead(name string) (raw []byte, resultErr error) {
	info, err := os.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || !singleLink(info) || info.Mode().Perm()&0077 != 0 || info.Size() > 8192 {
		return nil, ErrReconcile
	}
	file, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() {
		if file.Close() != nil {
			raw, resultErr = nil, ErrReconcile
		}
	}()
	after, err := file.Stat()
	if err != nil || !os.SameFile(info, after) {
		return nil, ErrReconcile
	}
	return io.ReadAll(io.LimitReader(file, 8193))
}

func exclusiveWrite(name string, raw []byte) error {
	f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(raw)
	return errors.Join(writeErr, f.Sync(), f.Close())
}

// Prepare reserves the maximum logical byte allowance, records creation intent
// durably, and materializes a fresh directory. It does NOT publish a session or
// initialize a second history. No HTTP 201 is legal until PostgreSQL also commits
// session/start, ownership, provenance and the idempotent response.
func (m *Manager) Prepare(ctx context.Context, owner auth.Principal, corpusID string) (result *Workspace, err error) {
	if !m.mu.TryLock() {
		return nil, ErrBusy
	}
	defer m.mu.Unlock()
	if m.stopped.Load() {
		return nil, ErrBusy
	}
	ctx, cancel := context.WithCancel(ctx)
	m.cancelMu.Lock()
	m.cancel = cancel
	if m.stopped.Load() {
		cancel()
	}
	m.cancelMu.Unlock()
	defer func() { cancel(); m.cancelMu.Lock(); m.cancel = nil; m.cancelMu.Unlock() }()
	if !owner.Valid() {
		return nil, ErrNotFound
	}
	var corpus Corpus
	if corpusID != "" {
		corpus, err = m.catalog.Authorized(owner, corpusID)
		if err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Check corpus authorization before capacity so an inaccessible corpus always
	// remains not-found, even when the managed workspace allowance is exhausted.
	if len(m.journals) >= m.limits.MaxWorkspaces || int64(len(m.journals)+1) > m.limits.MaxManagedBytes/m.limits.MaxWorkspaceBytes {
		return nil, ErrQuota
	}
	idToken, err := auth.RandomToken()
	if err != nil {
		return nil, err
	}
	token, err := auth.RandomToken()
	if err != nil {
		return nil, err
	}
	j := Journal{ID: "s_" + idToken, Manager: m.managerID, Token: token, Owner: owner, CorpusID: corpus.ID, CorpusVersion: corpus.Version, CorpusSHA256: corpus.SHA256}
	raw, err := json.Marshal(j)
	if err != nil {
		return nil, err
	}
	journalPath := filepath.Join(m.roots.State, m.journalName(j.ID))
	if err := exclusiveWrite(journalPath, raw); err != nil {
		return nil, errors.Join(err, ErrReconcile) // A partial intent may remain.
	}
	m.journals[j.ID] = j
	if err := syncDirectory(m.roots.State); err != nil {
		return nil, errors.Join(err, ErrReconcile)
	}
	container := m.container(j.ID)
	created := false
	var createdInfo os.FileInfo
	defer func() {
		if err == nil {
			return
		}
		// This call KNOWS whether it created the directory. Recovery after a
		// process crash requires marker evidence instead, never this assumption.
		if created {
			current, statErr := os.Lstat(container)
			if statErr != nil || createdInfo == nil || !os.SameFile(createdInfo, current) || current.Mode()&os.ModeSymlink != 0 {
				err = errors.Join(err, ErrReconcile)
				return // a replaced directory is not ours to delete
			}
			if cleanupErr := errors.Join(os.RemoveAll(container), syncDirectory(m.roots.Workspaces)); cleanupErr != nil {
				err = errors.Join(err, cleanupErr, ErrReconcile)
			}
		}
		if !created || directoryMissing(container) {
			removeErr := os.Remove(journalPath)
			syncErr := syncDirectory(m.roots.State)
			if removeErr == nil {
				delete(m.journals, j.ID)
			}
			// Callers release their DB reservation only when cleanup is confirmed;
			// ErrReconcile signals that local evidence may remain.
			if removeErr != nil || syncErr != nil {
				err = errors.Join(err, removeErr, syncErr, ErrReconcile)
			}
		} else {
			err = errors.Join(err, ErrReconcile) // Container still present.
		}
	}()
	if err = os.Mkdir(container, 0700); err != nil {
		return nil, err
	}
	created = true
	createdInfo, err = os.Lstat(container)
	if err != nil {
		return nil, err
	}
	if err = exclusiveWrite(filepath.Join(container, ".owner"), []byte(j.Manager+":"+j.Token)); err != nil {
		return nil, err
	}
	workDir := filepath.Join(container, "files")
	if err = os.Mkdir(workDir, 0700); err != nil {
		return nil, err
	}
	if corpusID != "" {
		root, openErr := m.openCorpus(corpus.Directory)
		if openErr != nil {
			return nil, ErrCorpusUnavailable
		}
		digest, copyErr := copySnapshotRoot(ctx, root, workDir, m.limits)
		closeErr := root.Close()
		if copyErr != nil || closeErr != nil {
			return nil, errors.Join(ErrCorpusUnavailable, copyErr, closeErr)
		}
		if digest != corpus.SHA256 {
			return nil, ErrCorpusUnavailable
		}
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if err = errors.Join(syncDirectory(workDir), syncDirectory(container), syncDirectory(m.roots.Workspaces)); err != nil {
		return nil, err
	}
	return &Workspace{Journal: j, WorkDir: workDir}, nil
}

func (m *Manager) openCorpus(name string) (*os.Root, error) {
	parent, err := os.OpenRoot(m.roots.Corpora)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	current := ""
	for _, part := range strings.Split(filepath.ToSlash(filepath.Clean(name)), "/") {
		current = filepath.Join(current, part)
		info, err := parent.Lstat(current)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, ErrUnsafePath
		}
	}
	return parent.OpenRoot(name)
}

func directoryMissing(name string) bool {
	_, err := os.Lstat(name)
	return errors.Is(err, os.ErrNotExist)
}

// Confirm is called only after authoritative metadata/event/idempotency commit.
func (m *Manager) Confirm(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped.Load() {
		return ErrBusy
	}
	return m.confirmLocked(id)
}

func (m *Manager) confirmLocked(id string) error {
	j, ok := m.journals[id]
	if !ok {
		return ErrNotFound
	}
	if err := m.checkMarker(j); err != nil {
		return err
	}
	j.Ready = true
	raw, err := json.Marshal(j)
	if err != nil {
		return err
	}
	// Temporary journal is ours; an existing temporary file is never reused.
	token, err := auth.RandomToken()
	if err != nil {
		return err
	}
	tmp := filepath.Join(m.roots.State, "journal-"+token+".tmp")
	if err := exclusiveWrite(tmp, raw); err != nil {
		return err
	}
	defer os.Remove(tmp)
	if err := os.Rename(tmp, filepath.Join(m.roots.State, m.journalName(id))); err != nil {
		return err
	}
	if err := syncDirectory(m.roots.State); err != nil {
		return err
	}
	m.journals[id] = j
	return nil
}

func (m *Manager) checkMarker(j Journal) error {
	info, err := os.Lstat(m.container(j.ID))
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return ErrReconcile
	}
	raw, err := privateRead(filepath.Join(m.container(j.ID), ".owner"))
	if err != nil || string(raw) != j.Manager+":"+j.Token {
		return ErrReconcile
	}
	return nil
}

// Reconcile uses authoritative DB evidence. A DB error never becomes "absent".
// Markerless/replaced directories are retained for manual investigation. Ready
// resources missing from the DB are also retained, not silently destroyed.
func (m *Manager) Reconcile(ctx context.Context, committed func(context.Context, Journal) (bool, error)) error {
	if committed == nil {
		return ErrReconcile
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped.Load() {
		return ErrBusy
	}
	for id, j := range m.journals {
		if err := ctx.Err(); err != nil {
			return err
		}
		exists, err := committed(ctx, j)
		if err != nil {
			return err
		}
		if !exists && j.Ready {
			return ErrReconcile
		}
		if !exists && directoryMissing(m.container(id)) {
			// Crash after durable intent but before mkdir: only our journal exists.
			if err := os.Remove(filepath.Join(m.roots.State, m.journalName(id))); err != nil {
				return err
			}
			if err := syncDirectory(m.roots.State); err != nil {
				return err
			}
			delete(m.journals, id)
			continue
		}
		if err := m.checkMarker(j); err != nil {
			return err
		}
		if exists {
			continue
		} // PostgreSQL remains the authority, not Ready.
		if err := os.RemoveAll(m.container(id)); err != nil {
			return err
		}
		if err := syncDirectory(m.roots.Workspaces); err != nil {
			return err
		}
		if err := os.Remove(filepath.Join(m.roots.State, m.journalName(id))); err != nil {
			return err
		}
		if err := syncDirectory(m.roots.State); err != nil {
			return err
		}
		delete(m.journals, id)
	}
	return nil
}

// Close refuses new preparations and cancels setup without waiting on the copy
// mutex. Lifecycle owners must also call Join before releasing DB/permit resources.
func (m *Manager) Close() error {
	m.stopped.Store(true)
	m.cancelMu.Lock()
	defer m.cancelMu.Unlock()
	if m.cancel != nil {
		m.cancel()
	}
	return nil
}
