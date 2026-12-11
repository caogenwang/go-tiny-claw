//go:build linux || darwin

package storage

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/eventstream"
	"github.com/caogenwang/go-tiny-claw/internal/platform/replay"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// Actual committed reads and transactional LISTEN/NOTIFY, not an HTTP stream.
func TestPostgresSharedReplay(t *testing.T) {
	d := postgresFixture(t)
	permit, _ := startedFixture(t, d)
	_, ws, _, _ := createPGSession(t, d)
	sid := ws.Journal.ID
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var reads atomic.Int32
	h := eventstream.New(func(ctx context.Context, p auth.Principal, s string, after int64, limit int) (replay.Page, bool, error) {
		reads.Add(1)
		source, err := d.SessionAuthorization(ctx, p, s)
		if err != nil {
			return replay.Page{}, false, err
		}
		if source.Journal.CorpusID != "" {
			return replay.Page{}, false, workspace.ErrNotFound
		} // empty-workspace fixture only
		return d.HistoryPage(ctx, p, s, after, limit)
	})
	defer func() { <-h.Close() }()
	sub := func(p auth.Principal, after int64) *eventstream.Subscription {
		t.Helper()
		s, err := h.Subscribe(p, sid, after)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	next := func(s *eventstream.Subscription) eventstream.Batch {
		t.Helper()
		b, err := s.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	l := observeListener(t, d, h.Wake, h.WakeAll)
	receive(t, l.ready)
	wantHint := func() {
		t.Helper()
		if got := receive(t, l.hints); got != sid {
			t.Fatal("wrong session hint")
		}
	}
	a, b := sub(pgOwner, 0), sub(pgOwner, 0)
	for _, s := range []*eventstream.Subscription{a, b} {
		got := next(s)
		if got.Len() != 1 || got.Frame(0).Event != "checkpoint" || got.Frame(0).Seq != 1 {
			t.Fatal(got)
		}
	}
	if reads.Load() != 1 {
		t.Fatal("initial projection not shared", reads.Load())
	}
	foreign := sub(auth.Principal{TenantID: pgOwner.TenantID, UserID: "other"}, 0)
	if got, err := foreign.Next(ctx); !errors.Is(err, workspace.ErrNotFound) || got.Len() != 0 {
		t.Fatal("foreign cache access", got, err)
	}
	accepted := acceptFixture(t, d, permit, pgOwner, sid, strings.Repeat("k", 16))
	wantHint() // queued, no new content
	claim, err := d.ClaimNext(ctx, permit, ExecutionLimits{1, 1})
	if err != nil || claim == nil || claim.Binding.RunID != accepted.RunID {
		t.Fatal(err)
	}
	wantHint() // claimed, no new content
	store, err := d.OpenEventStore(ctx, pgOwner, sid, &claim.Binding)
	if err != nil {
		t.Fatal(err)
	}
	seq := int64(1)
	for _, v := range []struct {
		typ  string
		body any
	}{
		{session.TypeAssistantMessage, session.AssistantMessage{Phase: "thinking", Content: "PRIVATE"}},
		{session.TypeTurnEnd, session.TurnEnd{Turn: 1, Reason: "model_stopped"}},
		{session.TypeSessionEnd, session.SessionEnd{Reason: "model_stopped"}},
	} {
		seq, err = store.Append(ctx, seq, v.typ, v.body)
		if err != nil {
			t.Fatal(err)
		}
		wantHint()
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*eventstream.Subscription{a, b} {
		got := next(s)
		if got.Len() != 1 {
			t.Fatal("expected one public turn event", got)
		}
		f := got.Frame(0)
		if f.Event != "content" || f.Seq != 2 || !strings.Contains(f.JSON, "PRIVATE") || strings.Contains(f.JSON, "usage") {
			t.Fatal("thinking projection mismatch", got)
		}
		got = next(s)
		if got.Len() != 1 || got.Frame(0).Event != "content" || got.Frame(0).Seq != seq-1 {
			t.Fatal("missing public turn event", got)
		}
	}
	if _, err = d.FinalizeRun(ctx, permit, pgOwner, sid, claim.Binding, run.CompletionEvidence{ExecutorStopped: true, CloseConfirmed: true}); err != nil {
		t.Fatal(err)
	}
	wantHint() // terminal committed: release the parked session/end
	got := next(a)
	if got.Len() != 1 || got.Frame(0).Seq != seq {
		t.Fatal("missing confirmed end", got)
	}
	var e replay.PublicEvent
	if err := json.Unmarshal([]byte(got.Frame(0).JSON), &e); err != nil || e.Type != session.TypeSessionEnd || e.RunID != accepted.RunID {
		t.Fatal(e, err)
	}
	b.Close()
	reconnected := sub(pgOwner, seq-1)
	if r := next(reconnected); r.Len() != 1 || r.Frame(0) != got.Frame(0) {
		t.Fatal("resume lost confirmed end", r)
	}
}
