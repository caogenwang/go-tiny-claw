package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
)

var ErrTraceUnconfirmed = errors.New("trace resource confirmation lost")

// TraceLimits bounds retained allocations, not just running tasks. Byte limits
// are logical reservations; only Write enforces actual artifact bytes. The
// allocator-aware Executor hooks use Write; legacy direct trace/spill do not.
type TraceLimits struct {
	MaxRuns, MaxTenantRuns, MaxFiles             int
	MaxRunBytes, MaxManagedBytes, MaxTenantBytes int64
	Retention                                    time.Duration
}

func DefaultTraceLimits() TraceLimits {
	return TraceLimits{MaxRuns: 1000, MaxTenantRuns: 100, MaxFiles: 32,
		MaxRunBytes: 32 << 20, MaxManagedBytes: 1 << 30, MaxTenantBytes: 256 << 20,
		Retention: 24 * time.Hour}
}

func (l TraceLimits) valid() bool {
	return l.MaxRuns > 0 && l.MaxRuns <= 10000 && l.MaxTenantRuns > 0 && l.MaxTenantRuns <= l.MaxRuns &&
		l.MaxFiles > 0 && l.MaxFiles <= 32 && l.MaxRunBytes > 0 && l.MaxRunBytes <= 64<<20 &&
		l.MaxManagedBytes >= l.MaxRunBytes && l.MaxManagedBytes <= 1<<40 &&
		l.MaxTenantBytes >= l.MaxRunBytes && l.MaxTenantBytes <= l.MaxManagedBytes &&
		l.Retention >= time.Hour && l.Retention <= 30*24*time.Hour
}

// TraceAllocation is a private lifecycle capability, NEVER an HTTP DTO/path.
// Its directory is empty on Prepare, separate from its container ownership mark.
type TraceAllocation struct {
	RunID, SessionID, Directory, Token string
	Owner                              auth.Principal
}

type traceFile struct {
	Name  string `json:"name"`
	Bytes int64  `json:"bytes"`
}

type traceRecord struct {
	Version                       int `json:"version"`
	Pool, Token, RunID, SessionID string
	Owner                         auth.Principal
	State                         string
	MaxBytes                      int64
	MaxFiles                      int
	SealedAt                      time.Time
	Files                         []traceFile
}

// TraceAllocator owns only artifacts it creates. The outer service must acquire
// and retain the single-instance permit before opening this allocator. Close
// joins local operations; it does not close a DB/permit or seal unfinished runs.
// Host writers and blocking disk I/O are outside a hard sandbox/deadline claim.
type TraceAllocator struct {
	mu                     sync.Mutex
	outputGate             sync.RWMutex // Joins downloads for prune/Close, never taken by writers.
	sealed                 sync.Map     // run ID -> immutable acknowledged sealed traceRecord.
	stopped                atomic.Bool
	manager                *Manager
	root, recordsDir, pool string
	rootInfo, recordsInfo  os.FileInfo
	limits                 TraceLimits
	records                map[string]traceRecord
	faultMu                sync.Mutex // A download can discover an integrity fault outside mu.
	fault                  error
	released               bool
	now                    func() time.Time
	writeArtifact          func(string, []byte) error // Private filesystem test seams.
	readOutput             func(*os.Root, traceFile) ([]byte, error)
}

// NewTraceAllocator never adopts populated, markerless, or incomplete resources.
// Restart validates retained ownership/contents and reconstructs reservations,
// but does not execute tasks, repair intents, or silently reclaim missing data.
func NewTraceAllocator(m *Manager, root string, limits TraceLimits) (*TraceAllocator, error) {
	if m == nil || m.stopped.Load() || !limits.valid() {
		return nil, ErrReconcile
	}
	before, err := os.Lstat(root)
	if err != nil || !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
		return nil, ErrReconcile
	}
	root, err = canonicalDirectory(root, true)
	if err != nil {
		return nil, ErrReconcile
	}
	for _, platform := range []string{m.roots.Corpora, m.roots.Workspaces, m.roots.State} {
		if !disjointDirectories(root, platform) {
			return nil, ErrReconcile
		}
	}
	if !m.traceBound.CompareAndSwap(false, true) {
		return nil, ErrBusy
	}
	opened := false
	defer func() {
		if !opened {
			m.traceBound.Store(false)
		}
	}()
	a := &TraceAllocator{manager: m, root: root, recordsDir: filepath.Join(root, "_records"), limits: limits, records: make(map[string]traceRecord), now: time.Now, writeArtifact: exclusiveWrite, readOutput: readTraceOutput}
	a.rootInfo, err = os.Lstat(root)
	if err != nil {
		return nil, ErrReconcile
	}
	identity, err := privateRead(filepath.Join(m.roots.State, "workspace-manager.owner"))
	if err != nil || string(identity) != m.managerID {
		return nil, ErrReconcile
	}
	marker := filepath.Join(root, ".trace-owner")
	raw, err := privateRead(marker)
	if errors.Is(err, os.ErrNotExist) {
		entries, readErr := traceEntries(root, 1)
		if readErr != nil || len(entries) != 0 {
			return nil, ErrReconcile
		}
		a.pool, err = auth.RandomToken()
		if err != nil {
			return nil, err
		}
		if err := exclusiveWrite(marker, []byte(m.managerID+":"+a.pool)); err != nil {
			return nil, err
		}
		if err := os.Mkdir(a.recordsDir, 0700); err != nil {
			return nil, err
		}
		if err := syncDirectory(root); err != nil {
			return nil, err
		}
	} else {
		if err != nil || len(raw) != 87 || string(raw[:44]) != m.managerID+":" {
			return nil, ErrReconcile
		}
		a.pool = string(raw[44:])
	}
	a.recordsInfo, err = tracePrivateDirectory(a.recordsDir)
	if err != nil {
		return nil, err
	}
	if err := a.check(); err != nil {
		return nil, err
	}
	entries, err := traceEntries(a.recordsDir, limits.MaxRuns)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		raw, err := privateRead(filepath.Join(a.recordsDir, entry.Name()))
		if err != nil {
			return nil, ErrReconcile
		}
		var r traceRecord
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if dec.Decode(&r) != nil || dec.Decode(new(any)) != io.EOF || !a.validRecord(r) || entry.Name() != r.RunID+".json" {
			return nil, ErrReconcile
		}
		canonical, err := json.Marshal(r)
		if err != nil || !bytes.Equal(raw, canonical) {
			return nil, ErrReconcile
		}
		if r.State != "ready" && r.State != "sealed" {
			return nil, ErrReconcile
		}
		if !a.capacity(r.Owner.TenantID) {
			return nil, ErrQuota
		}
		if err := a.checkAllocation(r); err != nil {
			return nil, err
		}
		a.records[r.RunID] = r
		if r.State == "sealed" {
			a.sealed.Store(r.RunID, r)
		}
	}
	if err := a.checkInventory(); err != nil {
		return nil, err
	}
	opened = true
	return a, nil
}

func tracePrivateDirectory(name string) (os.FileInfo, error) {
	info, err := os.Lstat(name)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return nil, ErrReconcile
	}
	return info, nil
}

func traceEntries(name string, max int) ([]os.DirEntry, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, ErrReconcile
	}
	entries, readErr := f.ReadDir(max + 1)
	closeErr := f.Close()
	if (readErr != nil && !errors.Is(readErr, io.EOF)) || closeErr != nil || len(entries) > max {
		return nil, ErrReconcile
	}
	return entries, nil
}

func (a *TraceAllocator) check() error {
	if a.manager.stopped.Load() {
		return ErrReconcile
	}
	roots, err := ValidateRoots(a.manager.roots)
	if err != nil || roots != a.manager.roots {
		return ErrReconcile
	}
	identity, err := privateRead(filepath.Join(roots.State, "workspace-manager.owner"))
	if err != nil || string(identity) != a.manager.managerID {
		return ErrReconcile
	}
	for _, item := range []struct {
		name string
		info os.FileInfo
	}{{a.root, a.rootInfo}, {a.recordsDir, a.recordsInfo}} {
		info, err := tracePrivateDirectory(item.name)
		if err != nil || !os.SameFile(info, item.info) {
			return ErrReconcile
		}
	}
	raw, err := privateRead(filepath.Join(a.root, ".trace-owner"))
	if err != nil || string(raw) != a.manager.managerID+":"+a.pool {
		return ErrReconcile
	}
	for _, platform := range []string{roots.Corpora, roots.Workspaces, roots.State} {
		if !disjointDirectories(a.root, platform) {
			return ErrReconcile
		}
	}
	return nil
}

func (a *TraceAllocator) checkInventory() error {
	entries, err := traceEntries(a.root, a.limits.MaxRuns+2)
	if err != nil || len(entries) != len(a.records)+2 {
		return ErrReconcile
	}
	for _, entry := range entries {
		if entry.Name() == ".trace-owner" || entry.Name() == "_records" {
			continue
		}
		if _, ok := a.records[entry.Name()]; !ok {
			return ErrReconcile
		}
	}
	entries, err = traceEntries(a.recordsDir, a.limits.MaxRuns)
	if err != nil || len(entries) != len(a.records) {
		return ErrReconcile
	}
	for _, entry := range entries {
		id := strings.TrimSuffix(entry.Name(), ".json")
		if _, ok := a.records[id]; !ok || entry.Name() != id+".json" {
			return ErrReconcile
		}
	}
	return nil
}

func (a *TraceAllocator) capacity(tenant string) bool {
	count := 0
	for _, r := range a.records {
		if r.Owner.TenantID == tenant {
			count++
		}
	}
	return len(a.records) < a.limits.MaxRuns && int64(len(a.records)) < a.limits.MaxManagedBytes/a.limits.MaxRunBytes &&
		count < a.limits.MaxTenantRuns && int64(count) < a.limits.MaxTenantBytes/a.limits.MaxRunBytes
}

var traceName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}\.(json|txt)$`)

func (a *TraceAllocator) validRecord(r traceRecord) bool {
	if r.Version != 1 || r.Pool != a.pool || len(r.Token) != 43 || !ValidRunID(r.RunID) || !ValidSessionID(r.SessionID) || !r.Owner.Valid() || r.MaxBytes != a.limits.MaxRunBytes || r.MaxFiles != a.limits.MaxFiles || len(r.Files) > r.MaxFiles {
		return false
	}
	if r.State == "sealed" {
		if r.SealedAt.IsZero() {
			return false
		}
	} else if !r.SealedAt.IsZero() && r.State != "deleting" {
		return false
	}
	seen, total := make(map[string]bool), int64(0)
	for _, file := range r.Files {
		if !traceName.MatchString(file.Name) || seen[file.Name] || file.Bytes < 0 || file.Bytes > r.MaxBytes-total {
			return false
		}
		seen[file.Name], total = true, total+file.Bytes
	}
	return true
}

func (a *TraceAllocator) allocation(r traceRecord) TraceAllocation {
	return TraceAllocation{RunID: r.RunID, SessionID: r.SessionID, Owner: r.Owner, Token: r.Token, Directory: filepath.Join(a.root, r.RunID, "files")}
}

func (a *TraceAllocator) checkAllocation(r traceRecord) error {
	container := filepath.Join(a.root, r.RunID)
	if _, err := tracePrivateDirectory(container); err != nil {
		return err
	}
	raw, err := privateRead(filepath.Join(container, ".owner"))
	if err != nil || string(raw) != a.pool+":"+r.Token {
		return ErrReconcile
	}
	entries, err := traceEntries(container, 2)
	if err != nil || len(entries) != 2 {
		return ErrReconcile
	}
	for _, entry := range entries {
		if entry.Name() != ".owner" && entry.Name() != "files" {
			return ErrReconcile
		}
	}
	dir := a.allocation(r).Directory
	if _, err := tracePrivateDirectory(dir); err != nil {
		return err
	}
	entries, err = traceEntries(dir, r.MaxFiles)
	if err != nil || len(entries) != len(r.Files) {
		return ErrReconcile
	}
	files := make(map[string]int64)
	for _, file := range r.Files {
		files[file.Name] = file.Bytes
	}
	for _, entry := range entries {
		info, err := os.Lstat(filepath.Join(dir, entry.Name()))
		size, ok := files[entry.Name()]
		if err != nil || !ok || !info.Mode().IsRegular() || !singleLink(info) || info.Mode().Perm()&0077 != 0 || info.Size() != size {
			return ErrReconcile
		}
	}
	return nil
}

func (a *TraceAllocator) fail(err error) error {
	a.faultMu.Lock()
	defer a.faultMu.Unlock()
	if a.fault == nil {
		a.fault = errors.Join(ErrTraceUnconfirmed, err)
	}
	a.stopped.Store(true)
	return a.fault
}

// enter refuses waiting queues. Local operations serialize; Close still joins
// an already admitted Write/Sync/Close without goroutine timeout escape.
func (a *TraceAllocator) enter(ctx context.Context) error {
	if ctx == nil || a == nil {
		return ErrReconcile
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if a.stopped.Load() || !a.mu.TryLock() {
		return ErrBusy
	}
	if a.stopped.Load() {
		a.mu.Unlock()
		return ErrBusy
	}
	if err := a.check(); err != nil {
		err = a.fail(err)
		a.mu.Unlock()
		return err
	}
	if err := a.checkInventory(); err != nil {
		err = a.fail(err)
		a.mu.Unlock()
		return err
	}
	if err := ctx.Err(); err != nil {
		a.mu.Unlock()
		return err
	}
	return nil
}

func (a *TraceAllocator) save(r traceRecord, create bool) error {
	raw, err := json.Marshal(r)
	if err != nil || len(raw) > 8192 {
		return ErrReconcile
	}
	name := filepath.Join(a.recordsDir, r.RunID+".json")
	if create {
		if err := exclusiveWrite(name, raw); err != nil {
			return err
		}
		return syncDirectory(a.recordsDir)
	}
	// Before replacing, require our last acknowledged record, not just a name.
	previous, err := privateRead(name)
	want, marshalErr := json.Marshal(a.records[r.RunID])
	if err != nil || marshalErr != nil || !bytes.Equal(previous, want) {
		return ErrReconcile
	}
	token, err := auth.RandomToken()
	if err != nil {
		return err
	}
	tmp := filepath.Join(a.recordsDir, token+".tmp")
	if err := exclusiveWrite(tmp, raw); err != nil {
		return err
	}
	// On failure leave the evidence for startup/manual reconciliation.
	if err := os.Rename(tmp, name); err != nil {
		return err
	}
	return syncDirectory(a.recordsDir)
}

func (a *TraceAllocator) Prepare(ctx context.Context, p auth.Principal, sid, rid string) (TraceAllocation, error) {
	if !p.Valid() || !ValidSessionID(sid) || !ValidRunID(rid) {
		return TraceAllocation{}, ErrNotFound
	}
	if err := a.enter(ctx); err != nil {
		return TraceAllocation{}, err
	}
	defer a.mu.Unlock()
	if _, found := a.records[rid]; found {
		return TraceAllocation{}, ErrBusy
	}
	if !a.capacity(p.TenantID) {
		return TraceAllocation{}, ErrQuota
	}
	container := filepath.Join(a.root, rid)
	if _, err := os.Lstat(container); !errors.Is(err, os.ErrNotExist) {
		return TraceAllocation{}, a.fail(ErrReconcile)
	}
	token, err := auth.RandomToken()
	if err != nil {
		return TraceAllocation{}, err
	}
	if err := ctx.Err(); err != nil {
		return TraceAllocation{}, err
	}
	r := traceRecord{Version: 1, Pool: a.pool, Token: token, RunID: rid, SessionID: sid, Owner: p, State: "intent", MaxBytes: a.limits.MaxRunBytes, MaxFiles: a.limits.MaxFiles}
	// Reservation precedes disk intent. Any failed/ambiguous operation stops the
	// allocator, retains quota/evidence, and must not be retried automatically.
	a.records[rid] = r
	if err := a.save(r, true); err != nil {
		return TraceAllocation{}, a.fail(err)
	}
	if err := ctx.Err(); err != nil {
		return TraceAllocation{}, a.fail(err)
	}
	if err := os.Mkdir(container, 0700); err != nil {
		return TraceAllocation{}, a.fail(err)
	}
	if err := exclusiveWrite(filepath.Join(container, ".owner"), []byte(a.pool+":"+r.Token)); err != nil {
		return TraceAllocation{}, a.fail(err)
	}
	if err := os.Mkdir(a.allocation(r).Directory, 0700); err != nil {
		return TraceAllocation{}, a.fail(err)
	}
	if err := errors.Join(syncDirectory(container), syncDirectory(a.root)); err != nil {
		return TraceAllocation{}, a.fail(err)
	}
	r.State = "ready"
	if err := a.save(r, false); err != nil {
		return TraceAllocation{}, a.fail(err)
	}
	a.records[rid] = r
	if err := ctx.Err(); err != nil {
		return TraceAllocation{}, a.fail(err)
	}
	return a.allocation(r), nil
}

func (a *TraceAllocator) bound(allocation TraceAllocation) (traceRecord, error) {
	r, ok := a.records[allocation.RunID]
	if !ok || a.allocation(r) != allocation {
		return traceRecord{}, ErrNotFound
	}
	raw, err := privateRead(filepath.Join(a.recordsDir, r.RunID+".json"))
	want, marshalErr := json.Marshal(r)
	if err != nil || marshalErr != nil || !bytes.Equal(raw, want) {
		return traceRecord{}, a.fail(ErrReconcile)
	}
	if err := a.checkAllocation(r); err != nil {
		return traceRecord{}, a.fail(err)
	}
	return r, nil
}

// Lookup retrieves a retained private capability after a verified single-instance
// restart. It does not prove database ownership, current corpus grant, or a run's
// terminal state; the lifecycle must still obtain those authoritative facts.
func (a *TraceAllocator) Lookup(ctx context.Context, p auth.Principal, sid, rid string) (TraceAllocation, error) {
	if !p.Valid() || !ValidSessionID(sid) || !ValidRunID(rid) {
		return TraceAllocation{}, ErrNotFound
	}
	if err := a.enter(ctx); err != nil {
		return TraceAllocation{}, err
	}
	defer a.mu.Unlock()
	r, ok := a.records[rid]
	if !ok || r.Owner != p || r.SessionID != sid {
		return TraceAllocation{}, ErrNotFound
	}
	allocation := a.allocation(r)
	if _, err := a.bound(allocation); err != nil {
		return TraceAllocation{}, err
	}
	if err := ctx.Err(); err != nil {
		return TraceAllocation{}, err
	}
	return allocation, nil
}

// Write publishes a fixed-name, flat, private artifact exclusively. It does not
// truncate or refund after failure. Callers must not mutate data concurrently.
func (a *TraceAllocator) Write(ctx context.Context, allocation TraceAllocation, name string, data []byte) error {
	if !traceName.MatchString(name) {
		return ErrUnsafePath
	}
	if err := a.enter(ctx); err != nil {
		return err
	}
	defer a.mu.Unlock()
	r, err := a.bound(allocation)
	if err != nil {
		return err
	}
	if r.State != "ready" {
		return ErrBusy
	}
	total := int64(0)
	for _, file := range r.Files {
		if file.Name == name {
			return ErrBusy
		}
		total += file.Bytes
	}
	if len(r.Files) >= r.MaxFiles || int64(len(data)) > r.MaxBytes-total {
		return ErrQuota
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Clone the slice so a failed save cannot mutate the acknowledged record.
	r.Files = append(append([]traceFile(nil), r.Files...), traceFile{Name: name, Bytes: int64(len(data))})
	if err := a.save(r, false); err != nil {
		return a.fail(err)
	}
	a.records[r.RunID] = r
	if err := ctx.Err(); err != nil {
		return a.fail(err)
	}
	if err := a.writeArtifact(filepath.Join(allocation.Directory, name), data); err != nil {
		return a.fail(err)
	}
	if err := syncDirectory(allocation.Directory); err != nil {
		return a.fail(err)
	}
	if err := ctx.Err(); err != nil {
		return a.fail(err)
	}
	return nil
}

// Seal closes allocator writes, NOT the executor or a database run. The outer
// lifecycle must separately join actual execution before authorizing retention
// cleanup. Reservations remain charged throughout the retention period.
func (a *TraceAllocator) Seal(ctx context.Context, allocation TraceAllocation) error {
	if err := a.enter(ctx); err != nil {
		return err
	}
	defer a.mu.Unlock()
	r, err := a.bound(allocation)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.State == "sealed" {
		return nil
	}
	if r.State != "ready" {
		return ErrBusy
	}
	r.State, r.SealedAt = "sealed", a.now().UTC()
	if err := a.save(r, false); err != nil {
		return a.fail(err)
	}
	a.records[r.RunID] = r
	if err := ctx.Err(); err != nil {
		return a.fail(err)
	}
	a.sealed.Store(r.RunID, r)
	return nil
}

// PruneExpiredAtStartup runs before workers or HTTP are admitted. Snapshot only
// candidates from the bounded, recovered inventory; Prune rechecks each capability,
// retention and database authority. Never seal a ready record on behalf of a writer.
func (a *TraceAllocator) PruneExpiredAtStartup(ctx context.Context, terminal func(context.Context, TraceAllocation) (bool, error)) error {
	if terminal == nil {
		return ErrReconcile
	}
	if err := a.enter(ctx); err != nil {
		return err
	}
	now := a.now()
	var expired []TraceAllocation
	for _, r := range a.records {
		if r.State == "sealed" && !now.Before(r.SealedAt.Add(a.limits.Retention)) {
			expired = append(expired, a.allocation(r))
		}
	}
	a.mu.Unlock()
	sort.Slice(expired, func(i, j int) bool { return expired[i].RunID < expired[j].RunID })
	for _, allocation := range expired {
		if err := a.Prune(ctx, allocation, terminal); err != nil {
			return err // No retry, skip or fallback on ambiguous evidence.
		}
	}
	return ctx.Err()
}

// Prune is explicit, never a time-based background collector. terminal must
// confirm authoritative terminal status AND that the old executor has stopped;
// it is trusted finite lifecycle I/O, NEVER supplied by an HTTP caller. It runs
// before any deletion; error/unknown keeps all resources and stops the allocator.
// Only our listed ordinary files and empty owned directories are removed.
func (a *TraceAllocator) Prune(ctx context.Context, allocation TraceAllocation, terminal func(context.Context, TraceAllocation) (bool, error)) error {
	if terminal == nil {
		return ErrReconcile
	}
	if err := a.enter(ctx); err != nil {
		return err
	}
	defer a.mu.Unlock()
	r, err := a.bound(allocation)
	if err != nil {
		return err
	}
	if r.State != "sealed" || a.now().Before(r.SealedAt.Add(a.limits.Retention)) {
		return ErrBusy
	}
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	confirmed, err := terminal(probe, allocation)
	if err == nil {
		err = probe.Err()
	}
	cancel()
	if err != nil {
		return a.fail(err)
	}
	if !confirmed {
		return ErrBusy
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Recheck after external I/O. Unknown entries/links/markers retain everything.
	if err := a.check(); err != nil {
		return a.fail(err)
	}
	if err := a.checkInventory(); err != nil {
		return a.fail(err)
	}
	if _, err := a.bound(allocation); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	a.outputGate.Lock()
	defer a.outputGate.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	// Both operation gates are held: no writer or reader can now change fault.
	// A normal Close stops new admissions but must let this admitted prune finish.
	if a.fault != nil {
		return a.fault
	}
	r.State = "deleting"
	if err := a.save(r, false); err != nil {
		return a.fail(err)
	}
	a.records[r.RunID] = r
	if err := a.removeOwned(r); err != nil {
		return a.fail(err)
	}
	a.sealed.Delete(r.RunID)
	delete(a.records, r.RunID)
	return nil
}

// Deletion uses pinned os.Root handles, never absolute-path traversal or
// RemoveAll. All root closes complete before the caller releases reservations.
func (a *TraceAllocator) removeOwned(r traceRecord) error {
	return a.withOwnedTrace(r, removeTraceFiles)
}

func (a *TraceAllocator) withOwnedTrace(r traceRecord, use func(traceRecord, *os.Root, *os.Root, *os.Root, *os.Root) error) (err error) {
	root, err := os.OpenRoot(a.root)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	info, err := root.Stat(".")
	if err != nil || !os.SameFile(info, a.rootInfo) {
		return ErrReconcile
	}
	container, err := openTraceChild(root, r.RunID)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, container.Close()) }()
	payload, err := openTraceChild(container, "files")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, payload.Close()) }()
	records, err := openTraceChild(root, "_records")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, records.Close()) }()
	info, err = records.Stat(".")
	if err != nil || !os.SameFile(info, a.recordsInfo) {
		return ErrReconcile
	}
	marker, err := readTracePrivate(container, ".owner")
	if err != nil || string(marker) != a.pool+":"+r.Token {
		return ErrReconcile
	}
	marker, err = readTracePrivate(root, ".trace-owner")
	if err != nil || string(marker) != a.manager.managerID+":"+a.pool {
		return ErrReconcile
	}
	persisted, err := readTracePrivate(records, r.RunID+".json")
	want, marshalErr := json.Marshal(r)
	if err != nil || marshalErr != nil || !bytes.Equal(persisted, want) {
		return ErrReconcile
	}
	return use(r, root, container, payload, records)
}

func removeTraceFiles(r traceRecord, root, container, payload, records *os.Root) error {
	for _, file := range r.Files {
		info, err := payload.Lstat(file.Name)
		if err != nil || !info.Mode().IsRegular() || !singleLink(info) || info.Mode().Perm()&0077 != 0 || info.Size() != file.Bytes {
			return ErrReconcile
		}
	}
	for _, file := range r.Files {
		if err := payload.Remove(file.Name); err != nil {
			return err
		}
	}
	if err := syncTraceRoot(payload); err != nil {
		return err
	}
	if err := container.Remove("files"); err != nil {
		return err
	} // Empty only.
	if err := container.Remove(".owner"); err != nil {
		return err
	}
	if err := root.Remove(r.RunID); err != nil {
		return err
	} // Empty only.
	if err := syncTraceRoot(root); err != nil {
		return err
	}
	if err := records.Remove(r.RunID + ".json"); err != nil {
		return err
	}
	return syncTraceRoot(records)
}

func openTraceChild(parent *os.Root, name string) (*os.Root, error) {
	before, err := parent.Lstat(name)
	if err != nil || !before.IsDir() || before.Mode()&os.ModeSymlink != 0 || before.Mode().Perm()&0077 != 0 {
		return nil, ErrReconcile
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	after, err := root.Stat(".")
	if err != nil || !os.SameFile(before, after) {
		return nil, errors.Join(ErrReconcile, root.Close())
	}
	return root, nil
}

func readTracePrivate(root *os.Root, name string) ([]byte, error) {
	before, err := root.Lstat(name)
	if err != nil || !before.Mode().IsRegular() || !singleLink(before) || before.Mode().Perm()&0077 != 0 || before.Size() > 8192 {
		return nil, ErrReconcile
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	after, statErr := f.Stat()
	if statErr != nil || !os.SameFile(before, after) {
		return nil, errors.Join(ErrReconcile, f.Close())
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, 8193))
	closeErr := f.Close()
	if readErr != nil || closeErr != nil || len(raw) > 8192 {
		return nil, errors.Join(ErrReconcile, readErr, closeErr)
	}
	return raw, nil
}

func syncTraceRoot(root *os.Root) error {
	f, err := root.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func (a *TraceAllocator) Close() error {
	if a == nil {
		return nil
	}
	a.stopped.Store(true)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.outputGate.Lock()
	defer a.outputGate.Unlock()
	if a.fault == nil && !a.released {
		a.released = true
		a.manager.traceBound.Store(false)
	}
	return a.fault
}
