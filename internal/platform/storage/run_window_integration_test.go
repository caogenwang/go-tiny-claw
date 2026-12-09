//go:build linux || darwin

package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/eventstream"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

func TestPostgresStateVersionOnlyWake(t *testing.T) {
	d := postgresFixture(t)
	permit, _ := startedFixture(t, d)
	_, ws, _, _ := createPGSession(t, d)
	sid := ws.Journal.ID
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	a := acceptFixture(t, d, permit, pgOwner, sid, strings.Repeat("a", 16))
	b := acceptFixture(t, d, permit, pgOwner, sid, strings.Repeat("b", 16))
	h := eventstream.NewWithState(d.HistoryPage, d.RunWindow)
	defer func() { <-h.Close() }()
	listener := observeListener(t, d, h.Wake, h.WakeAll)
	receive(t, listener.ready)
	subscribe := func(p auth.Principal) *eventstream.Subscription {
		t.Helper()
		s, err := h.Subscribe(p, sid, 1)
		if err != nil {
			t.Fatal(err)
		}
		f, err := s.NextState(ctx)
		if err != nil || len(f) != 1 || f[0].Event != "run_sync" {
			t.Fatal("missing initial refresh", err)
		}
		return s
	}
	s := subscribe(pgOwner)
	states := func(sub *eventstream.Subscription) map[string]run.Snapshot {
		t.Helper()
		frames, err := sub.NextState(ctx)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]run.Snapshot{}
		for _, f := range frames {
			var snap run.Snapshot
			if f.Event != "run_state" || json.Unmarshal([]byte(f.JSON), &snap) != nil || snap.Validate() != nil || snap.SessionID != sid || out[snap.ID].ID != "" {
				t.Fatal("invalid state")
			}
			out[snap.ID] = snap
		}
		return out
	}
	first := states(s)
	if len(first) != 2 || first[a.RunID].Version != "1" || first[b.RunID].Version != "1" {
		t.Fatal("missing independent queued snapshots")
	}
	other := subscribe(auth.Principal{TenantID: pgOwner.TenantID, UserID: "other_user"})
	if f, err := other.NextState(ctx); !errors.Is(err, workspace.ErrNotFound) || len(f) != 0 {
		t.Fatal("foreign state cache hit", err)
	}
	if _, err := d.CancelRun(ctx, pgOwner, b.RunID); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, listener.hints); got != sid {
		t.Fatal("missing version-only hint")
	}
	changed := states(s)
	if len(changed) != 1 || changed[b.RunID].Version != "2" || changed[b.RunID].Status != run.Canceled {
		t.Fatal("cancel mixed up state")
	}
	if batch, err := s.Next(ctx); err != nil || batch.Len() != 0 {
		t.Fatal("unexpected content after queue cancel", err)
	}
	reconnect := subscribe(pgOwner)
	s.Close()
	current := states(reconnect)
	if len(current) != 2 || current[b.RunID].Status != run.Canceled || current[a.RunID].Version != "1" {
		t.Fatal("reconnect did not recover latest state")
	}
}

func TestPostgresRunWindowLimitsAndUsage(t *testing.T) {
	d := postgresFixture(t)
	permit, _ := startedFixture(t, d)
	_, ws, _, _ := createPGSession(t, d)
	sid := ws.Journal.ID
	ctx := context.Background()
	accept := func(i int) string {
		return acceptFixture(t, d, permit, pgOwner, sid, fmt.Sprintf("window_fixture_%04d", i)).RunID
	}
	// Reverse completion order deliberately so created_at is the wrong ordering.
	var terminal []string
	for i := range run.FinishedLimit + 2 {
		terminal = append(terminal, accept(i))
	}
	for i := len(terminal) - 1; i >= 0; i-- {
		if _, err := d.CancelRun(ctx, pgOwner, terminal[i]); err != nil {
			t.Fatal(err)
		}
	}
	var active []string
	for i := range run.LiveLimit + 2 {
		active = append(active, accept(100+i))
	}
	claim, err := d.ClaimNext(ctx, permit, ExecutionLimits{1, 1})
	if err != nil || claim == nil || claim.Binding.RunID != active[0] {
		t.Fatal("claim", err)
	}
	store, err := d.OpenEventStore(ctx, pgOwner, sid, &claim.Binding)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Append(ctx, 1, session.TypeAssistantMessage, session.AssistantMessage{Phase: "thinking", Content: "private", Usage: &session.Usage{PromptTokens: 7, CompletionTokens: 3}}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	rows, err := d.RunWindow(ctx, pgOwner, sid, nil)
	if err != nil || len(rows) != run.LiveLimit+run.FinishedLimit {
		t.Fatal("unbounded or incomplete window", len(rows), err)
	}
	known := map[string]int64{}
	for i, r := range rows {
		want := ""
		if i < run.LiveLimit {
			want = active[i]
		} else {
			want = terminal[i-run.LiveLimit]
		}
		if r.ID != want || r.Snapshot == nil || r.Snapshot.Validate() != nil {
			t.Fatal("wrong top-N selection", i)
		}
		known[r.ID] = r.Version
	}
	s := rows[0].Snapshot
	if s.Status != run.Running || s.RecordedUsage.Completeness != "partial" || *s.RecordedUsage.PromptTokens != 7 || *s.RecordedUsage.CompletionTokens != 3 {
		t.Fatal("state lost run-local usage")
	}
	// Isolated test-only damage. An unchanged version must not re-read its event
	// bytes. A cold refresh must check them and fail, not return unknown usage.
	if err := changed(d.pool.Exec(`UPDATE `+d.schema+`.web_events SET data=$1 WHERE session_id=$2 AND seq=2`, []byte("not-json"), sid)); err != nil {
		t.Fatal(err)
	}
	rows, err = d.RunWindow(ctx, pgOwner, sid, known)
	if err != nil || len(rows) != len(known) {
		t.Fatal("re-read unchanged usage", err)
	}
	for _, r := range rows {
		if r.Snapshot != nil || known[r.ID] != r.Version {
			t.Fatal("unchanged version resent")
		}
	}
	if rows, err := d.RunWindow(ctx, pgOwner, sid, nil); !errors.Is(err, session.ErrCorrupt) || rows != nil {
		t.Fatal("corrupt cold read returned partial state", err)
	}
}
