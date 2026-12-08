package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
)

func traceAllocatorFixture(t *testing.T, limits TraceLimits) (*TraceAllocator, *Manager, string) {
	t.Helper()
	catalog, err := NewCatalog(nil)
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewManager(testRoots(t), catalog, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	root := filepath.Join(filepath.Dir(m.roots.State), "traces")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	a, err := NewTraceAllocator(m, root, limits)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a, m, root
}

func smallTraceLimits() TraceLimits {
	return TraceLimits{MaxRuns: 3, MaxTenantRuns: 2, MaxFiles: 2, MaxRunBytes: 10, MaxManagedBytes: 30, MaxTenantBytes: 20, Retention: time.Hour}
}

func prepareTrace(t *testing.T, a *TraceAllocator, p auth.Principal, id string) TraceAllocation {
	t.Helper()
	allocation, err := a.Prepare(context.Background(), p, "s_fixture001", id)
	if err != nil {
		t.Fatal(err)
	}
	return allocation
}

func TestTraceAllocatorReservationsSurviveSealAndReopen(t *testing.T) {
	a, manager, root := traceAllocatorFixture(t, smallTraceLimits())
	allocation := prepareTrace(t, a, ownerA, "r_trace0001")
	entries, err := traceEntries(allocation.Directory, 1)
	if err != nil || len(entries) != 0 {
		t.Fatal("payload not empty", err)
	}
	if err := a.Write(context.Background(), allocation, "trace.json", []byte("12345")); err != nil {
		t.Fatal(err)
	}
	if err := a.Seal(context.Background(), allocation); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewTraceAllocator(manager, root, a.limits)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	// A repeated Close on the old object must not unbind the new allocator.
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := NewTraceAllocator(manager, root, a.limits); !errors.Is(err, ErrBusy) {
		t.Fatal("two live allocators", err)
	}
	got, err := reopened.Lookup(context.Background(), ownerA, allocation.SessionID, allocation.RunID)
	if err != nil || got != allocation {
		t.Fatal("retained capability lost", err)
	}
	if err := reopened.Write(context.Background(), allocation, "later.txt", nil); !errors.Is(err, ErrBusy) {
		t.Fatal("sealed run writable", err)
	}
	prepareTrace(t, reopened, ownerA, "r_trace0002")
	if _, err := reopened.Prepare(context.Background(), ownerA, allocation.SessionID, "r_trace0003"); !errors.Is(err, ErrQuota) {
		t.Fatal("sealed reservation refunded", err)
	}
	if _, err := reopened.Lookup(context.Background(), ownerB, allocation.SessionID, allocation.RunID); !errors.Is(err, ErrNotFound) {
		t.Fatal("foreign capability", err)
	}
	if _, err := reopened.Lookup(context.Background(), ownerA, "s_foreign001", allocation.RunID); !errors.Is(err, ErrNotFound) {
		t.Fatal("foreign session", err)
	}
}

func TestPruneExpiredAtStartupSelectsOnlyDueSealedRecords(t *testing.T) {
	ctx := context.Background()
	a, m, root := traceAllocatorFixture(t, smallTraceLimits())
	now := time.Now().UTC()
	a.now = func() time.Time { return now }
	due := prepareTrace(t, a, ownerA, "r_trace0001")
	fresh := prepareTrace(t, a, ownerA, "r_trace0002")
	ready := prepareTrace(t, a, ownerB, "r_trace0003")
	if err := a.Write(ctx, due, "output_000001.txt", []byte("expired")); err != nil {
		t.Fatal(err)
	}
	if err := a.Seal(ctx, due); err != nil {
		t.Fatal(err)
	}
	now = now.Add(a.limits.Retention)
	if err := a.Seal(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewTraceAllocator(m, root, a.limits)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	reopened.now = func() time.Time { return now }
	calls := 0
	if err := reopened.PruneExpiredAtStartup(ctx, func(op context.Context, allocation TraceAllocation) (bool, error) {
		calls++
		if _, bounded := op.Deadline(); !bounded || allocation != due {
			t.Fatal("unexpected authority probe", bounded, allocation.RunID)
		}
		return true, nil
	}); err != nil || calls != 1 {
		t.Fatal("startup prune", calls, err)
	}
	if _, err := os.Lstat(filepath.Dir(due.Directory)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("expired container remains", err)
	}
	for _, kept := range []TraceAllocation{fresh, ready} {
		if got, err := reopened.Lookup(ctx, kept.Owner, kept.SessionID, kept.RunID); got != kept || err != nil {
			t.Fatal("retained allocation changed", kept.RunID, err)
		}
	}
	prepareTrace(t, reopened, ownerA, "r_trace0004") // Only the deleted reservation is reusable.
}

func TestPruneExpiredAtStartupStopsOnMissingAuthority(t *testing.T) {
	ctx := context.Background()
	a, _, _ := traceAllocatorFixture(t, smallTraceLimits())
	now := time.Now().UTC()
	a.now = func() time.Time { return now }
	var records []TraceAllocation
	for _, rid := range []string{"r_trace0001", "r_trace0002"} {
		r := prepareTrace(t, a, ownerA, rid)
		records = append(records, r)
		if err := a.Seal(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(a.limits.Retention)
	calls := 0
	err := a.PruneExpiredAtStartup(ctx, func(context.Context, TraceAllocation) (bool, error) {
		calls++
		return false, ErrReconcile
	})
	if !errors.Is(err, ErrTraceUnconfirmed) || !errors.Is(err, ErrReconcile) || calls != 1 {
		t.Fatal("uncertainty ignored", calls, err)
	}
	for _, kept := range records {
		if _, err := os.Stat(kept.Directory); err != nil {
			t.Fatal("absent evidence", err)
		}
	}
}

func TestTraceAllocatorGlobalAndTenantCountAndByteQuotas(t *testing.T) {
	for _, mode := range []string{"global count", "global bytes", "tenant count", "tenant bytes"} {
		t.Run(mode, func(t *testing.T) {
			limits := smallTraceLimits()
			switch mode {
			case "global bytes":
				limits.MaxManagedBytes = 25
			case "tenant count":
				limits.MaxTenantRuns = 1
			case "tenant bytes":
				limits.MaxTenantBytes = 15
			}
			a, _, root := traceAllocatorFixture(t, limits)
			prepareTrace(t, a, ownerA, "r_trace0001")
			p := ownerA
			if mode == "global count" || mode == "global bytes" {
				prepareTrace(t, a, ownerB, "r_trace0002")
				p = auth.Principal{TenantID: "tenant_c", UserID: "user_a"}
				if mode == "global count" {
					prepareTrace(t, a, p, "r_trace0003")
				}
			}
			if _, err := a.Prepare(context.Background(), p, "s_fixture001", "r_rejected001"); !errors.Is(err, ErrQuota) {
				t.Fatal("quota bypassed", err)
			}
			if _, err := os.Lstat(filepath.Join(root, "r_rejected001")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("quota rejection created directory", err)
			}
			if _, err := os.Lstat(filepath.Join(root, "_records", "r_rejected001.json")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("quota rejection persisted intent", err)
			}
		})
	}
}

func TestTraceAllocatorWriteChecksBytesCountNamesAndBoundCapabilityBeforeIO(t *testing.T) {
	a, _, _ := traceAllocatorFixture(t, smallTraceLimits())
	allocation := prepareTrace(t, a, ownerA, "r_trace0001")
	ctx := context.Background()
	for _, name := range []string{"../trace.txt", "/trace.txt", "a/b.txt", "a\\b.txt", ".owner", "Trace.txt", "trace.txt/.."} {
		if err := a.Write(ctx, allocation, name, nil); !errors.Is(err, ErrUnsafePath) {
			t.Fatal("unsafe name accepted", name, err)
		}
	}
	wrong := allocation
	wrong.Token = "foreign"
	if err := a.Write(ctx, wrong, "trace.txt", nil); !errors.Is(err, ErrNotFound) {
		t.Fatal("capability unbound", err)
	}
	if err := a.Write(ctx, allocation, "large.txt", []byte("12345678901")); !errors.Is(err, ErrQuota) {
		t.Fatal("oversize accepted", err)
	}
	if err := a.Write(ctx, allocation, "first.txt", []byte("123456")); err != nil {
		t.Fatal(err)
	}
	if err := a.Write(ctx, allocation, "second.txt", []byte("12345")); !errors.Is(err, ErrQuota) {
		t.Fatal("aggregate bytes exceeded", err)
	}
	if err := a.Write(ctx, allocation, "second.txt", []byte("1234")); err != nil {
		t.Fatal(err)
	}
	if err := a.Write(ctx, allocation, "first.txt", nil); !errors.Is(err, ErrBusy) {
		t.Fatal("artifact overwritten", err)
	}
	if err := a.Write(ctx, allocation, "third.txt", nil); !errors.Is(err, ErrQuota) {
		t.Fatal("file count exceeded", err)
	}
	data, err := os.ReadFile(filepath.Join(allocation.Directory, "first.txt"))
	if err != nil || string(data) != "123456" {
		t.Fatal("file changed", err)
	}
	if len(a.records[allocation.RunID].Files) != 2 {
		t.Fatal("rejected writes reserved files")
	}
}

func TestTraceAllocatorCancellationConfigurationAndExclusiveManagerBinding(t *testing.T) {
	a, m, root := traceAllocatorFixture(t, smallTraceLimits())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.Prepare(ctx, ownerA, "s_fixture001", "r_trace0001"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := a.Prepare(nil, ownerA, "s_fixture001", "r_trace0001"); !errors.Is(err, ErrReconcile) {
		t.Fatal(err)
	}
	if _, err := a.Prepare(context.Background(), auth.Principal{}, "s_fixture001", "r_trace0001"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if len(a.records) != 0 {
		t.Fatal("invalid input touched quota")
	}
	if _, err := NewTraceAllocator(m, root, a.limits); !errors.Is(err, ErrBusy) {
		t.Fatal("second allocator bound", err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	for _, limits := range []TraceLimits{{}, {MaxRuns: 10001}, {MaxRunBytes: 1 << 62}} {
		if _, err := NewTraceAllocator(m, root, limits); !errors.Is(err, ErrReconcile) {
			t.Fatal("unsafe config accepted", err)
		}
	}
	if _, err := NewTraceAllocator(nil, root, smallTraceLimits()); !errors.Is(err, ErrReconcile) {
		t.Fatal(err)
	}
	if _, err := a.Prepare(context.Background(), ownerA, "s_fixture001", "r_trace0001"); !errors.Is(err, ErrBusy) {
		t.Fatal("closed allocator admitted", err)
	}
}

func TestTraceAllocatorUnsafeRootsAndUnknownResourcesAreNotAdopted(t *testing.T) {
	for _, mode := range []string{"public", "populated", "symlink", "state", "workspace", "corpus", "ancestor"} {
		t.Run(mode, func(t *testing.T) {
			a, m, root := traceAllocatorFixture(t, smallTraceLimits())
			if err := a.Close(); err != nil {
				t.Fatal(err)
			}
			candidate := filepath.Join(filepath.Dir(root), "candidate")
			if err := os.Mkdir(candidate, 0700); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "public":
				if err := os.Chmod(candidate, 0755); err != nil {
					t.Fatal(err)
				}
			case "populated":
				if err := os.WriteFile(filepath.Join(candidate, "retain"), []byte("sentinel"), 0600); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				link := candidate + "-link"
				if err := os.Symlink(candidate, link); err != nil {
					t.Fatal(err)
				}
				candidate = link
			case "state":
				candidate = m.roots.State
			case "workspace":
				candidate = m.roots.Workspaces
			case "corpus":
				candidate = m.roots.Corpora
			case "ancestor":
				candidate = filepath.Dir(root)
			}
			if _, err := NewTraceAllocator(m, candidate, smallTraceLimits()); err == nil {
				t.Fatal("unsafe root adopted")
			}
			if _, err := os.Lstat(candidate); err != nil {
				t.Fatal("root deleted", err)
			}
		})
	}
}

func TestTraceAllocatorChangedEvidenceStopsAndNeverPrunesUnknownResources(t *testing.T) {
	for _, mode := range []string{"marker", "unknown file", "unknown directory", "hardlink", "payload symlink", "public payload", "record", "manager"} {
		t.Run(mode, func(t *testing.T) {
			a, _, root := traceAllocatorFixture(t, smallTraceLimits())
			allocation := prepareTrace(t, a, ownerA, "r_trace0001")
			if err := a.Write(context.Background(), allocation, "trace.txt", []byte("sentinel")); err != nil {
				t.Fatal(err)
			}
			if err := a.Seal(context.Background(), allocation); err != nil {
				t.Fatal(err)
			}
			a.now = func() time.Time { return a.records[allocation.RunID].SealedAt.Add(2 * time.Hour) }
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			switch mode {
			case "marker":
				must(os.WriteFile(filepath.Join(root, allocation.RunID, ".owner"), []byte("foreign"), 0600))
			case "unknown file":
				must(os.WriteFile(filepath.Join(allocation.Directory, "unknown.txt"), []byte("retain"), 0600))
			case "unknown directory":
				must(os.Mkdir(filepath.Join(allocation.Directory, "unknown"), 0700))
			case "hardlink":
				must(os.Link(filepath.Join(allocation.Directory, "trace.txt"), filepath.Join(root, "linked")))
			case "payload symlink":
				must(os.Rename(allocation.Directory, allocation.Directory+"-retained"))
				must(os.Symlink(allocation.Directory+"-retained", allocation.Directory))
			case "public payload":
				must(os.Chmod(allocation.Directory, 0755))
			case "record":
				must(os.WriteFile(filepath.Join(a.recordsDir, allocation.RunID+".json"), []byte(`{}`), 0600))
			case "manager":
				must(os.WriteFile(filepath.Join(a.manager.roots.State, "workspace-manager.owner"), []byte("foreign"), 0600))
			}
			called := false
			err := a.Prune(context.Background(), allocation, func(context.Context, TraceAllocation) (bool, error) { called = true; return true, nil })
			if !errors.Is(err, ErrTraceUnconfirmed) || called || !a.stopped.Load() {
				t.Fatal("changed evidence allowed deletion", err)
			}
			if _, err := os.Stat(filepath.Join(allocation.Directory, "trace.txt")); err != nil {
				t.Fatal("artifact deleted", err)
			}
			if !errors.Is(a.Close(), ErrTraceUnconfirmed) {
				t.Fatal("close lost uncertainty")
			}
		})
	}
}

func TestTraceAllocatorRestartRejectsIncompleteUnknownAndChangedRecords(t *testing.T) {
	for _, mode := range []string{"intent", "deleting", "missing payload", "unknown run", "unknown record", "record alias", "lower quota"} {
		t.Run(mode, func(t *testing.T) {
			a, m, root := traceAllocatorFixture(t, smallTraceLimits())
			allocation := prepareTrace(t, a, ownerA, "r_trace0001")
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			switch mode {
			case "intent", "deleting":
				r := a.records[allocation.RunID]
				r.State = mode
				must(a.save(r, false))
			case "missing payload":
				must(os.Rename(allocation.Directory, filepath.Join(root, "retain-payload")))
			case "unknown run":
				must(os.Mkdir(filepath.Join(root, "r_unknown001"), 0700))
			case "unknown record":
				must(os.WriteFile(filepath.Join(a.recordsDir, "unknown.json"), []byte(`{}`), 0600))
			case "record alias":
				name := filepath.Join(a.recordsDir, allocation.RunID+".json")
				raw, err := os.ReadFile(name)
				must(err)
				must(os.WriteFile(name, append([]byte(" \n"), raw...), 0600))
			case "lower quota":
				prepareTrace(t, a, ownerB, "r_trace0002")
			}
			must(a.Close())
			limits := smallTraceLimits()
			if mode == "lower quota" {
				limits.MaxManagedBytes = 10
				limits.MaxTenantBytes = 10
			}
			if _, err := NewTraceAllocator(m, root, limits); err == nil {
				t.Fatal("unconfirmed restart accepted")
			}
			if _, err := os.Stat(filepath.Join(root, allocation.RunID, ".owner")); err != nil {
				t.Fatal("restart deleted evidence", err)
			}
		})
	}
}

func TestTraceAllocatorRetentionRequiresTerminalProofAndOnlyRemovesOwnedFiles(t *testing.T) {
	a, _, root := traceAllocatorFixture(t, smallTraceLimits())
	allocation := prepareTrace(t, a, ownerA, "r_trace0001")
	if err := a.Write(context.Background(), allocation, "trace.txt", []byte("sentinel")); err != nil {
		t.Fatal(err)
	}
	if err := a.Seal(context.Background(), allocation); err != nil {
		t.Fatal(err)
	}
	called := 0
	proof := func(context.Context, TraceAllocation) (bool, error) { called++; return true, nil }
	if err := a.Prune(context.Background(), allocation, proof); !errors.Is(err, ErrBusy) || called != 0 {
		t.Fatal("early retention deletion", err)
	}
	sealed := a.records[allocation.RunID].SealedAt
	a.now = func() time.Time { return sealed.Add(time.Hour) }
	if err := a.Prune(context.Background(), allocation, func(context.Context, TraceAllocation) (bool, error) { return false, nil }); !errors.Is(err, ErrBusy) {
		t.Fatal("unknown execution deleted", err)
	}
	if _, err := os.Stat(allocation.Directory); err != nil {
		t.Fatal("nonterminal resources removed", err)
	}
	if err := a.Prune(context.Background(), allocation, proof); err != nil || called != 1 {
		t.Fatal("confirmed cleanup failed", err)
	}
	if _, err := os.Lstat(filepath.Join(root, allocation.RunID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("owned container retained", err)
	}
	if _, err := os.Lstat(root); err != nil {
		t.Fatal("administrator root removed", err)
	}
	if len(a.records) != 0 {
		t.Fatal("confirmed cleanup did not release quota")
	}
	fresh := prepareTrace(t, a, ownerA, allocation.RunID)
	if fresh.Token == allocation.Token {
		t.Fatal("ownership token reused")
	}
	if err := a.Write(context.Background(), allocation, "stale.txt", nil); !errors.Is(err, ErrNotFound) {
		t.Fatal("stale capability adopted fresh allocation", err)
	}
}

func TestTraceAllocatorTerminalFailureOrLateACKRetainsResources(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprint(late), func(t *testing.T) {
			a, _, _ := traceAllocatorFixture(t, smallTraceLimits())
			allocation := prepareTrace(t, a, ownerA, "r_trace0001")
			if err := a.Seal(context.Background(), allocation); err != nil {
				t.Fatal(err)
			}
			sealed := a.records[allocation.RunID].SealedAt
			a.now = func() time.Time { return sealed.Add(time.Hour) }
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			sentinel := errors.New("fixture terminal authority lost")
			err := a.Prune(ctx, allocation, func(context.Context, TraceAllocation) (bool, error) {
				if late {
					cancel()
					return true, nil
				}
				return false, sentinel
			})
			if !errors.Is(err, ErrTraceUnconfirmed) || !a.stopped.Load() {
				t.Fatal("terminal fault downgraded", err)
			}
			if !late && !errors.Is(err, sentinel) {
				t.Fatal("authority error lost", err)
			}
			if late && !errors.Is(err, context.Canceled) {
				t.Fatal("late ACK accepted", err)
			}
			if _, err := os.Stat(allocation.Directory); err != nil {
				t.Fatal("unconfirmed cleanup removed data", err)
			}
		})
	}
}

func TestTraceAllocatorWriteFailureKeepsReservationAndStopsWithoutRetry(t *testing.T) {
	for _, wrote := range []bool{false, true} {
		t.Run(fmt.Sprint(wrote), func(t *testing.T) {
			a, m, root := traceAllocatorFixture(t, smallTraceLimits())
			allocation := prepareTrace(t, a, ownerA, "r_trace0001")
			sentinel := errors.New("fixture artifact write/close unconfirmed")
			calls := 0
			a.writeArtifact = func(name string, data []byte) error {
				calls++
				if wrote {
					if err := exclusiveWrite(name, data); err != nil {
						return err
					}
				}
				return sentinel
			}
			if err := a.Write(context.Background(), allocation, "trace.txt", []byte("12345")); !errors.Is(err, ErrTraceUnconfirmed) || !errors.Is(err, sentinel) {
				t.Fatal(err)
			}
			if err := a.Write(context.Background(), allocation, "trace.txt", nil); !errors.Is(err, ErrBusy) {
				t.Fatal("failed write retried", err)
			}
			if calls != 1 || len(a.records[allocation.RunID].Files) != 1 || a.records[allocation.RunID].Files[0].Bytes != 5 {
				t.Fatal("uncertain write refunded or retried")
			}
			if _, err := os.Stat(filepath.Join(root, allocation.RunID, ".owner")); err != nil {
				t.Fatal("uncertainty deleted ownership", err)
			}
			if !errors.Is(a.Close(), ErrTraceUnconfirmed) {
				t.Fatal("close hid fault")
			}
			if _, err := NewTraceAllocator(m, root, a.limits); !errors.Is(err, ErrBusy) {
				t.Fatal("faulted manager reopened allocator", err)
			}
			// New lifecycle stand-in (no actual process restart/permit proof). A
			// persisted intent with a missing file must not be silently refunded.
			if !wrote {
				next, err := NewManager(m.roots, m.catalog, m.limits)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = next.Close() })
				if _, err := NewTraceAllocator(next, root, a.limits); !errors.Is(err, ErrReconcile) {
					t.Fatal("incomplete write accepted on reopen", err)
				}
			}
		})
	}
}

func TestTraceAllocatorCloseWaitsForActualArtifactWrite(t *testing.T) {
	a, _, _ := traceAllocatorFixture(t, smallTraceLimits())
	allocation := prepareTrace(t, a, ownerA, "r_trace0001")
	entered, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	a.writeArtifact = func(name string, data []byte) error { close(entered); <-release; return exclusiveWrite(name, data) }
	written := make(chan error, 1)
	go func() { written <- a.Write(context.Background(), allocation, "trace.txt", []byte("12345")) }()
	<-entered
	closed := make(chan error, 1)
	go func() { closed <- a.Close() }()
	select {
	case err := <-closed:
		t.Fatal("Close detached writer", err)
	default:
	}
	close(release)
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(allocation.Directory, "trace.txt"))
	if err != nil || string(data) != "12345" {
		t.Fatal("joined write not confirmed", err)
	}
}

func TestTraceAllocatorCloseJoinsAdmittedOperationAndConcurrentQuotaIsBounded(t *testing.T) {
	a, _, _ := traceAllocatorFixture(t, smallTraceLimits())
	var wg sync.WaitGroup
	var successes atomic.Int32
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := a.Prepare(context.Background(), ownerA, "s_fixture001", fmt.Sprintf("r_parallel%02d", i))
			if err == nil {
				successes.Add(1)
			} else if !errors.Is(err, ErrBusy) && !errors.Is(err, ErrQuota) {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	if successes.Load() < 1 || successes.Load() > 2 || len(a.records) != int(successes.Load()) {
		t.Fatal("concurrent reservations escaped bounds")
	}
	var allocation TraceAllocation
	for _, r := range a.records {
		allocation = a.allocation(r)
		break
	}
	if err := a.Seal(context.Background(), allocation); err != nil {
		t.Fatal(err)
	}
	sealed := a.records[allocation.RunID].SealedAt
	a.now = func() time.Time { return sealed.Add(time.Hour) }
	entered, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	pruned := make(chan error, 1)
	go func() {
		pruned <- a.Prune(context.Background(), allocation, func(context.Context, TraceAllocation) (bool, error) { close(entered); <-release; return true, nil })
	}()
	<-entered
	closed := make(chan error, 1)
	go func() { closed <- a.Close() }()
	select {
	case err := <-closed:
		t.Fatal("Close escaped actual operation", err)
	default:
	}
	if _, err := a.Prepare(context.Background(), ownerB, "s_fixture001", "r_afterclose001"); !errors.Is(err, ErrBusy) {
		t.Fatal("operation admitted while joining", err)
	}
	close(release)
	if err := <-pruned; err != nil {
		t.Fatal(err)
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
}
