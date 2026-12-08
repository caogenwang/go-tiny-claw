package eventstream

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/replay"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

const sid = "s_fixture001"

var owner = auth.Principal{TenantID: "tenant", UserID: "user"}

func page(next, head int64, items ...replay.PublicEvent) replay.Page {
	return replay.Page{NextSeq: strconv.FormatInt(next, 10), HighWaterSeq: strconv.FormatInt(head, 10), HasMore: next < head, Items: items}
}
func event(seq int64, typ, text string) replay.PublicEvent {
	return replay.PublicEvent{Seq: strconv.FormatInt(seq, 10), Type: typ, RunID: "r_fixture001", Data: map[string]string{"content": text}}
}
func subscribe(t *testing.T, h *Hub, p auth.Principal, id string, after int64) *Subscription {
	t.Helper()
	s, err := h.Subscribe(p, id, after)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
func pull(s *Subscription) <-chan result {
	c := make(chan result, 1)
	go func() { b, e := s.Next(context.Background()); c <- result{b, e} }()
	return c
}
func next(t *testing.T, s *Subscription) Batch {
	t.Helper()
	b, err := s.Next(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func joined(h *Hub) { <-h.Close() }

func TestSharedReadAndReconnectSuffix(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		var reads atomic.Int32
		h := New(func(ctx context.Context, p auth.Principal, id string, after int64, limit int) (replay.Page, bool, error) {
			reads.Add(1)
			if p != owner || id != sid || limit != scanLimit {
				t.Error("wrong binding or limit")
			}
			if after > 3 {
				return replay.Page{}, false, replay.ErrCursorAhead
			}
			select {
			case <-gate:
			case <-ctx.Done():
				return replay.Page{}, false, ctx.Err()
			}
			return page(3, 3, event(2, "user/message", "hello\nworld")), false, nil
		})
		defer joined(h)
		a := subscribe(t, h, owner, sid, 0)
		b := subscribe(t, h, owner, sid, 1)
		synctest.Wait()
		if reads.Load() != 0 {
			t.Fatal("read before subscription requested history")
		}
		ra := pull(a)
		synctest.Wait()
		rb := pull(b)
		synctest.Wait()
		if reads.Load() != 1 {
			t.Fatalf("%d reads during snapshot", reads.Load())
		}
		close(gate)
		for _, r := range []result{<-ra, <-rb} {
			if r.err != nil || r.batch.Len() != 2 {
				t.Fatal(r)
			}
			c, k := r.batch.Frame(0), r.batch.Frame(1)
			if c.Event != "content" || c.Seq != 2 || strings.Contains(c.JSON, "\n") || !strings.Contains(c.JSON, `hello\nworld`) || k != (Frame{3, "checkpoint", `{"next_seq":"3"}`}) {
				t.Fatal(c, k)
			}
		}
		b.Close()
		b = subscribe(t, h, owner, sid, 2)
		if suffix := next(t, b); suffix.Len() != 1 || suffix.Frame(0).Seq != 3 || reads.Load() != 1 {
			t.Fatal("replayed wrong suffix or missed cache", suffix, reads.Load())
		}
		bad := subscribe(t, h, owner, sid, 100)
		if _, err := bad.Next(context.Background()); !errors.Is(err, replay.ErrCursorAhead) {
			t.Fatal(err)
		}
		late := subscribe(t, h, owner, sid, 3)
		if got := next(t, late); got.Len() != 0 || reads.Load() != 2 {
			t.Fatal(got, reads.Load())
		}
	})
}

func TestBarrierWakeDuringSnapshotAndMissedNotification(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var reads atomic.Int32
		h := New(func(ctx context.Context, _ auth.Principal, _ string, after int64, _ int) (replay.Page, bool, error) {
			switch reads.Add(1) {
			case 1: // Snapshot captured while the end is still unconfirmed.
				if after != 0 {
					t.Error(after)
				}
				select {
				case <-release:
				case <-ctx.Done():
					return replay.Page{}, false, ctx.Err()
				}
				return page(2, 3), true, nil
			case 2:
				if after != 2 {
					t.Error("advanced past barrier", after)
				}
				return page(3, 3, event(3, "session/end", "confirmed")), false, nil
			default:
				if after != 3 {
					t.Error("duplicate end", after)
				}
				return page(4, 4), false, nil
			}
		})
		defer joined(h)
		a := subscribe(t, h, owner, sid, 0)
		b := subscribe(t, h, owner, sid, 2)
		ra := pull(a)
		synctest.Wait()
		rb := pull(b)
		synctest.Wait()
		for range 1000 {
			h.Wake(sid)
		}
		close(release)
		if got := <-ra; got.err != nil || got.batch.Len() != 1 || got.batch.Frame(0).Seq != 2 {
			t.Fatal("early checkpoint", got)
		}
		if got := <-rb; got.err != nil || got.batch.Len() != 0 {
			t.Fatal(got)
		}
		ra, rb = pull(a), pull(b)
		synctest.Wait()
		if reads.Load() != 1 {
			t.Fatal("spinning at barrier", reads.Load())
		}
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		for _, r := range []result{<-ra, <-rb} {
			if r.err != nil || r.batch.Len() != 1 || r.batch.Frame(0).Seq != 3 || r.batch.Frame(0).Event != "content" {
				t.Fatal(r)
			}
		}
		if reads.Load() != 2 {
			t.Fatal("wake was lost or duplicated", reads.Load())
		}
		// No hint this time; only the periodic compensation finds seq 4.
		ra, rb = pull(a), pull(b)
		synctest.Wait()
		if reads.Load() != 2 {
			t.Fatal("busy polling", reads.Load())
		}
		time.Sleep(pollInterval)
		synctest.Wait()
		for _, r := range []result{<-ra, <-rb} {
			if r.err != nil || r.batch.Len() != 1 || r.batch.Frame(0).Seq != 4 {
				t.Fatal(r)
			}
		}
		if reads.Load() != 3 {
			t.Fatal("polling per connection", reads.Load())
		}
	})
}

func TestSlowReaderAndOversizeInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cursors []int64
		h := New(func(_ context.Context, _ auth.Principal, _ string, after int64, _ int) (replay.Page, bool, error) {
			cursors = append(cursors, after)
			return page(after+1, 6, event(after+1, "assistant/message", strings.Repeat("x", cacheBytes+1))), false, nil
		})
		defer joined(h)
		slow := subscribe(t, h, owner, sid, 1)
		fast := subscribe(t, h, owner, sid, 1)
		for i := int64(2); i <= 6; i++ {
			b := next(t, fast)
			if b.Len() != 1 || b.Frame(0).Seq != i {
				t.Fatal("fast writer stalled", i)
			}
		}
		if b := next(t, slow); b.Frame(0).Seq != 2 {
			t.Fatal("slow writer lost its cursor")
		}
		again := subscribe(t, h, owner, sid, 1)
		if b := next(t, again); b.Frame(0).Seq != 2 || fmt.Sprint(cursors) != "[1 2 3 4 5 1 1]" {
			t.Fatal("oversize interval retained or skipped", cursors)
		}
	})
}

func TestIdentitySessionAndSourceFailureIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		h := New(func(_ context.Context, p auth.Principal, id string, after int64, _ int) (replay.Page, bool, error) {
			calls++
			if p != owner {
				return replay.Page{}, false, workspace.ErrNotFound
			}
			if after == 2 {
				return replay.Page{}, false, session.ErrCorrupt
			}
			return page(2, 3, event(2, "user/message", id)), false, nil
		})
		defer joined(h)
		a := subscribe(t, h, owner, sid, 1)
		next(t, a)
		for _, other := range []auth.Principal{{TenantID: "other", UserID: owner.UserID}, {TenantID: owner.TenantID, UserID: "other"}} {
			foreign := subscribe(t, h, other, sid, 1)
			if b, err := foreign.Next(context.Background()); !errors.Is(err, workspace.ErrNotFound) || b.Len() != 0 {
				t.Fatal("cross-principal cache hit", b, err)
			}
		}
		b := subscribe(t, h, owner, "s_fixture002", 1)
		if got := next(t, b); !strings.Contains(got.Frame(0).JSON, "s_fixture002") {
			t.Fatal("cross-session cache hit")
		}
		peer := subscribe(t, h, owner, sid, 1)
		if _, err := a.Next(context.Background()); !errors.Is(err, session.ErrCorrupt) {
			t.Fatal(err)
		}
		if got, err := peer.Next(context.Background()); !errors.Is(err, session.ErrCorrupt) || got.Len() != 0 || calls != 5 {
			t.Fatal("partially served failed group", err, calls)
		}
	})
}

func TestAdmissionReadSlotsAndActualJoin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := make(chan struct{}, maxGroups)
		release := make(chan struct{})
		h := New(func(ctx context.Context, _ auth.Principal, _ string, _ int64, _ int) (replay.Page, bool, error) {
			calls <- struct{}{}
			<-ctx.Done()
			<-release
			return replay.Page{}, false, ctx.Err()
		})
		id := func(i int) string { return fmt.Sprintf("s_%08d", i) }
		var subs []*Subscription
		for i := 0; i < maxGroups; i++ {
			s := subscribe(t, h, owner, id(i), 0)
			subs = append(subs, s)
			pull(s)
		}
		if _, err := h.Subscribe(owner, id(maxGroups), 0); !errors.Is(err, ErrBusy) {
			t.Fatal("group limit", err)
		}
		synctest.Wait()
		if len(calls) != maxReads {
			t.Fatal("database slot limit", len(calls))
		}
		if _, err := subs[0].Next(context.Background()); !errors.Is(err, ErrBusy) {
			t.Fatal("concurrent pulls", err)
		}
		for i := 1; i < maxPerGroup; i++ {
			subscribe(t, h, owner, id(0), 0)
		}
		if _, err := h.Subscribe(owner, id(0), 0); !errors.Is(err, ErrBusy) {
			t.Fatal("per group limit", err)
		}
		n := maxGroups + maxPerGroup - 1
		for i := 1; n < maxSubscribers; i++ {
			for j := 1; j < maxPerGroup && n < maxSubscribers; j++ {
				subscribe(t, h, owner, id(i), 0)
				n++
			}
		}
		if _, err := h.Subscribe(owner, id(maxGroups-1), 0); !errors.Is(err, ErrBusy) {
			t.Fatal("subscriber limit", err)
		}
		done := h.Close()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("join returned before actual reader exit")
		default:
		}
		if _, err := h.Subscribe(owner, sid, 0); !errors.Is(err, ErrClosed) {
			t.Fatal("new admission after close", err)
		}
		close(release)
		<-done
		<-h.Close()
		if len(calls) != maxReads {
			t.Fatal("read after cancellation")
		}
	})
}

func TestLastCloseAndCanceledPull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		stopped := make(chan struct{})
		release := make(chan struct{})
		h := New(func(ctx context.Context, _ auth.Principal, _ string, _ int64, _ int) (replay.Page, bool, error) {
			close(started)
			<-ctx.Done()
			close(stopped)
			<-release
			return replay.Page{}, false, ctx.Err()
		})
		defer joined(h)
		a := subscribe(t, h, owner, sid, 0)
		b := subscribe(t, h, owner, sid, 0)
		ctx, cancel := context.WithCancel(context.Background())
		c := make(chan error, 1)
		go func() { _, err := a.Next(ctx); c <- err }()
		<-started
		cancel()
		if err := <-c; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		a.Close()
		synctest.Wait()
		select {
		case <-stopped:
			t.Fatal("one disconnect canceled shared reader")
		default:
		}
		r := pull(b)
		synctest.Wait()
		b.Close()
		if got := <-r; !errors.Is(got.err, ErrClosed) {
			t.Fatal(got)
		}
		<-stopped
		if _, err := h.Subscribe(owner, sid, 0); !errors.Is(err, ErrBusy) {
			t.Fatal("old reader still unwinding", err)
		}
		close(release)
		synctest.Wait()
		reopened := subscribe(t, h, owner, sid, 0)
		reopened.Close()
	})
}
