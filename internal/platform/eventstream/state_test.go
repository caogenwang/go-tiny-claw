package eventstream

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/replay"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

type stateReply struct {
	f   []StateFrame
	err error
}

func pullState(ctx context.Context, s *Subscription) <-chan stateReply {
	ch := make(chan stateReply, 1)
	go func() { f, err := s.NextState(ctx); ch <- stateReply{f, err} }()
	return ch
}
func mustSync(t *testing.T, s *Subscription) {
	t.Helper()
	f, err := s.NextState(context.Background())
	if err != nil || len(f) != 1 || f[0] != (StateFrame{"run_sync", `{"session_id":"s_fixture001","refresh_runs":true}`}) {
		t.Fatal("expected only sync", f, err)
	}
}
func expectState(t *testing.T, r stateReply, versions ...string) {
	t.Helper()
	if r.err != nil || len(r.f) != len(versions) {
		t.Fatal("unexpected state", r)
	}
	for i, v := range versions {
		var s run.Snapshot
		if r.f[i].Event != "run_state" || json.Unmarshal([]byte(r.f[i].JSON), &s) != nil || s.Validate() != nil || s.Version != v {
			t.Fatal("bad frame", r.f[i])
		}
	}
}
func stateRow(id string, v int64, known map[string]int64) run.WindowRow {
	row := run.WindowRow{ID: id, Version: v}
	if known[id] != v {
		row.Snapshot = &run.Snapshot{ID: id, SessionID: sid, Version: strconv.FormatInt(v, 10), Status: run.Queued, CreatedAt: time.Unix(1, 0).UTC(), RecordedUsage: run.RecordedUsage{Completeness: "unknown"}}
	}
	return row
}
func idleContent(_ context.Context, _ auth.Principal, _ string, after int64, _ int) (replay.Page, bool, error) {
	return page(after, after), false, nil
}

func TestStateSharesWindowAndNeverMovesContentCursor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		const aID = "r_fixture001"
		const bID = "r_fixture002"
		var reads atomic.Int32
		var version atomic.Int64
		version.Store(9)
		var omitB atomic.Bool
		h := NewWithState(func(ctx context.Context, p auth.Principal, id string, after int64, n int) (replay.Page, bool, error) {
			if after != 5 {
				t.Errorf("state moved content cursor to %d", after)
			}
			return idleContent(ctx, p, id, after, n)
		}, func(_ context.Context, p auth.Principal, id string, known map[string]int64) ([]run.WindowRow, error) {
			reads.Add(1)
			if p != owner || id != sid {
				t.Error("wrong scope")
			}
			rows := []run.WindowRow{stateRow(aID, version.Load(), known)}
			if !omitB.Load() {
				rows = append(rows, stateRow(bID, 1, known))
			}
			return rows, nil
		})
		defer joined(h)
		a, b := subscribe(t, h, owner, sid, 5), subscribe(t, h, owner, sid, 5)
		mustSync(t, a)
		mustSync(t, b)
		if reads.Load() != 0 {
			t.Fatal("read without demand")
		}
		expectState(t, <-pullState(ctx, a), "9", "1")
		expectState(t, <-pullState(ctx, b), "9", "1")
		if reads.Load() != 1 {
			t.Fatal("initial state not shared")
		}
		p := pullState(ctx, a)
		synctest.Wait()
		if _, err := a.NextState(ctx); !errors.Is(err, ErrBusy) {
			t.Fatal(err)
		}
		for range 200 {
			h.Wake(sid)
		}
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		if reads.Load() != 2 {
			t.Fatal("hints not coalesced", reads.Load())
		}
		select {
		case <-p:
			t.Fatal("duplicate frames")
		default:
		}
		// No new hint: periodic catch-up compares numerically across 9 -> 10.
		version.Store(10)
		time.Sleep(pollInterval)
		expectState(t, <-p, "10")
		if v := next(t, a); v.Len() != 0 {
			t.Fatal("state generated content")
		}
		// Slow peer skips intermediate state; a departed member asks for a full list.
		omitB.Store(true)
		version.Store(11)
		h.WakeAll()
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		p = pullState(ctx, b)
		r := <-p
		if r.err != nil || len(r.f) != 2 || r.f[0] != syncFrame(sid) {
			t.Fatal("window loss not signaled", r)
		}
		expectState(t, stateReply{r.f[1:], nil}, "11")
		b.Close()
		b = subscribe(t, h, owner, sid, 5)
		mustSync(t, b)
		expectState(t, <-pullState(ctx, b), "11")
		n := reads.Load()
		time.Sleep(3 * pollInterval)
		if reads.Load() != n {
			t.Fatal("polled without waiting consumers")
		}
	})
}

func TestStateCancellationAndGroupJoin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		h := NewWithState(idleContent, func(ctx context.Context, _ auth.Principal, _ string, _ map[string]int64) ([]run.WindowRow, error) {
			close(entered)
			<-release
			return nil, ctx.Err()
		})
		a := subscribe(t, h, owner, sid, 1)
		mustSync(t, a)
		ctx, cancel := context.WithCancel(context.Background())
		p := pullState(ctx, a)
		<-entered
		cancel()
		if r := <-p; !errors.Is(r.err, context.Canceled) {
			t.Fatal(r)
		}
		p = pullState(context.Background(), a)
		synctest.Wait()
		a.Close()
		if r := <-p; !errors.Is(r.err, ErrClosed) {
			t.Fatal(r)
		}
		if _, err := h.Subscribe(owner, sid, 1); !errors.Is(err, ErrBusy) {
			t.Fatal("replaced an unjoined reader", err)
		}
		done := h.Close()
		select {
		case <-done:
			t.Fatal("premature join")
		default:
		}
		close(release)
		<-done
	})
}

func TestStateRejectsInvalidOrIncompleteWindow(t *testing.T) {
	for _, test := range []string{"missing", "duplicate", "sid", "backward", "mismatch", "overflow"} {
		t.Run(test, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := NewWithState(idleContent, func(_ context.Context, _ auth.Principal, _ string, known map[string]int64) ([]run.WindowRow, error) {
					r := stateRow("r_fixture001", 10, nil)
					if known == nil {
						return []run.WindowRow{r}, nil
					}
					switch test {
					case "missing":
						r.Version++
						r.Snapshot = nil
					case "duplicate":
						return []run.WindowRow{r, r}, nil
					case "sid":
						r.Snapshot.SessionID = "s_another001"
					case "backward":
						r.Version--
					case "mismatch":
						r.Snapshot.ID = "r_another001"
					case "overflow":
						return make([]run.WindowRow, run.LiveLimit+run.FinishedLimit+1), nil
					}
					return []run.WindowRow{r}, nil
				})
				defer joined(h)
				a := subscribe(t, h, owner, sid, 1)
				mustSync(t, a)
				expectState(t, <-pullState(context.Background(), a), "10")
				pending := pullState(context.Background(), a)
				h.Wake(sid)
				r := <-pending
				if !errors.Is(r.err, session.ErrCorrupt) || r.f != nil {
					t.Fatal("bad window accepted", r)
				}
			})
		})
	}
}
