package session

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
)

const firstOutput = "output_000001.txt"

func TestReadOutputRequiresOwnedRetainedSealedEntry(t *testing.T) {
	ctx := context.Background()
	a, m, root := traceAllocatorFixture(t, smallTraceLimits())
	s := prepareTrace(t, a, ownerA, "r_trace0001")
	want := []byte{0, 0xff, '\n'}
	if err := a.Write(ctx, s, firstOutput, want); err != nil {
		t.Fatal(err)
	}
	if err := a.Write(ctx, s, "trace.json", nil); err != nil {
		t.Fatal(err)
	}
	check := func(p auth.Principal, sid, rid, name string, denied bool) {
		t.Helper()
		got, err := a.ReadOutput(ctx, p, sid, rid, name)
		if denied {
			if !errors.Is(err, ErrNotFound) || got != nil {
				t.Fatalf("read %s was not hidden: %v", name, err)
			}
		} else if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("read mismatch %q: %v", got, err)
		}
	}
	check(ownerA, s.SessionID, s.RunID, firstOutput, true)
	if err := a.Seal(ctx, s); err != nil {
		t.Fatal(err)
	}
	check(ownerA, s.SessionID, s.RunID, firstOutput, false)
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	a, err := NewTraceAllocator(m, root, smallTraceLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	check(ownerA, s.SessionID, s.RunID, firstOutput, false)
	check(ownerB, s.SessionID, s.RunID, firstOutput, true)
	check(auth.Principal{TenantID: ownerA.TenantID, UserID: "user_other"}, s.SessionID, s.RunID, firstOutput, true)
	check(ownerA, "s_other0001", s.RunID, firstOutput, true)
	check(ownerA, s.SessionID, "r_other0001", firstOutput, true)
	for _, name := range []string{"trace.json", "output_000032.txt", "output_000033.txt", "../" + firstOutput} {
		check(ownerA, s.SessionID, s.RunID, name, true)
	}
	expires := a.records[s.RunID].SealedAt.Add(a.limits.Retention)
	a.now = func() time.Time { return expires }
	check(ownerA, s.SessionID, s.RunID, firstOutput, true)
}

func TestReadOutputLocalIntegrityFaultRetainsBinding(t *testing.T) {
	for _, damage := range []string{"changed mode", "changed size", "extra link", "missing registered file", "changed record"} {
		t.Run(damage, func(t *testing.T) {
			ctx := context.Background()
			a, m, _ := traceAllocatorFixture(t, smallTraceLimits())
			s := prepareTrace(t, a, ownerA, "r_trace0001")
			if err := a.Write(ctx, s, firstOutput, []byte("bytes")); err != nil {
				t.Fatal(err)
			}
			if err := a.Seal(ctx, s); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(s.Directory, firstOutput)
			var err error
			switch damage {
			case "changed mode":
				err = os.Chmod(path, 0644)
			case "changed size":
				err = os.Truncate(path, 1)
			case "extra link":
				err = os.Link(path, filepath.Join(s.Directory, "alias"))
			case "missing registered file":
				err = os.Remove(path)
			case "changed record":
				err = os.WriteFile(filepath.Join(a.recordsDir, s.RunID+".json"), []byte("{}"), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := a.ReadOutput(ctx, ownerA, s.SessionID, s.RunID, firstOutput)
			if got != nil || !errors.Is(err, ErrTraceUnconfirmed) || !errors.Is(a.Close(), ErrTraceUnconfirmed) || !m.traceBound.Load() {
				t.Fatal("integrity fault not retained", err)
			}
		})
	}
}

func TestReadOutputJoinsPruneAndCloseButNotWriters(t *testing.T) {
	for _, op := range []string{"close", "prune", "cancel"} {
		t.Run(op, func(t *testing.T) {
			ctx := context.Background()
			a, _, _ := traceAllocatorFixture(t, smallTraceLimits())
			var clock atomic.Int64
			clock.Store(time.Now().Unix())
			a.now = func() time.Time { return time.Unix(clock.Load(), 0) }
			s := prepareTrace(t, a, ownerA, "r_trace0001")
			other := prepareTrace(t, a, ownerB, "r_trace0002")
			if err := a.Write(ctx, s, firstOutput, []byte("ok")); err != nil {
				t.Fatal(err)
			}
			if err := a.Seal(ctx, s); err != nil {
				t.Fatal(err)
			}
			opened, resume := make(chan struct{}), make(chan struct{})
			defer close(resume)
			a.readOutput = func(root *os.Root, f traceFile) ([]byte, error) {
				close(opened)
				<-resume
				return readTraceOutput(root, f)
			}
			readCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			readDone := make(chan error, 1)
			go func() { _, err := a.ReadOutput(readCtx, ownerA, s.SessionID, s.RunID, firstOutput); readDone <- err }()
			select {
			case <-opened:
			case <-time.After(time.Second * 3):
				t.Fatal("reader not admitted")
			}
			if err := a.Write(ctx, other, firstOutput, []byte("other")); err != nil {
				t.Fatal("reader blocked unrelated writer", err)
			}
			join := make(chan error, 1)
			var want error
			switch op {
			case "cancel":
				cancel()
				want = context.Canceled
			case "close":
				go func() { join <- a.Close() }()
				want = ErrBusy
			case "prune":
				clock.Add(int64(a.limits.Retention / time.Second))
				proof := make(chan struct{})
				go func() {
					join <- a.Prune(ctx, s, func(context.Context, TraceAllocation) (bool, error) { close(proof); return true, nil })
				}()
				select {
				case <-proof:
				case <-time.After(3 * time.Second):
					t.Fatal("no authority check")
				}
				want = ErrNotFound
			}
			if op != "cancel" {
				select {
				case err := <-join:
					t.Fatal("join passed active read", err)
				case <-time.After(30 * time.Millisecond):
				}
			}
			resume <- struct{}{}
			if err := <-readDone; !errors.Is(err, want) {
				t.Fatalf("read = %v, want %v", err, want)
			}
			if op != "cancel" {
				if err := <-join; err != nil {
					t.Fatal(err)
				}
			} else if err := a.Close(); err != nil {
				t.Fatal("request cancellation poisoned allocator", err)
			}
		})
	}
}
