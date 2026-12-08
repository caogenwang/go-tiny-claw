//go:build linux || darwin

package storage

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/replay"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

func TestPostgresHistoryPage(t *testing.T) {
	d := postgresFixture(t)
	permit, _ := startedFixture(t, d)
	_, ws, _, _ := createPGSession(t, d)
	sid := ws.Journal.ID
	ctx := context.Background()
	for _, owner := range []auth.Principal{{TenantID: pgOwner.TenantID, UserID: "other"}, {TenantID: "other", UserID: pgOwner.UserID}} {
		if _, _, err := d.HistoryPage(ctx, owner, sid, 100, 1); !errors.Is(err, workspace.ErrNotFound) {
			t.Fatal("foreign cursor probed head", err)
		}
	}
	if _, _, err := d.HistoryPage(ctx, pgOwner, sid, 2, 1); !errors.Is(err, replay.ErrCursorAhead) {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		a := acceptFixture(t, d, permit, pgOwner, sid, strings.Repeat(string(rune('a'+i)), 16))
		c, err := d.ClaimNext(ctx, permit, ExecutionLimits{1, 1})
		if err != nil || c == nil || c.Binding.RunID != a.RunID {
			t.Fatal("claim", err)
		}
		store, err := d.OpenEventStore(ctx, pgOwner, sid, &c.Binding)
		if err != nil {
			t.Fatal(err)
		}
		before, err := store.Head(ctx)
		if err != nil {
			t.Fatal(err)
		}
		seq := before
		for _, v := range []struct {
			typ  string
			body any
		}{
			{session.TypeAssistantMessage, session.AssistantMessage{Phase: "thinking", Content: "PRIVATE", Usage: &session.Usage{PromptTokens: i, CompletionTokens: i}}},
			{session.TypeUserMessage, session.UserMessage{Content: "hello"}},
			{session.TypeTurnEnd, session.TurnEnd{Turn: i, Reason: "model_stopped"}},
			{session.TypeSessionEnd, session.SessionEnd{Reason: "model_stopped", Usage: session.Usage{PromptTokens: 999, CompletionTokens: 99}}},
		} {
			seq, err = store.Append(ctx, seq, v.typ, v.body)
			if err != nil {
				t.Fatal(err)
			}
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		p, wait, err := d.HistoryPage(ctx, pgOwner, sid, before, 1)
		if err != nil || wait || len(p.Items) != 0 || !p.HasMore {
			t.Fatal(p, wait, err)
		}
		p, wait, err = d.HistoryPage(ctx, pgOwner, sid, before, 500)
		if err != nil || !wait || len(p.Items) != 2 || !p.HasMore || p.NextSeq != p.Items[1].Seq {
			t.Fatal(p, wait, err)
		}
		_, err = d.FinalizeRun(ctx, permit, pgOwner, sid, c.Binding, run.CompletionEvidence{ExecutorStopped: true, CloseConfirmed: true})
		if err != nil {
			t.Fatal(err)
		}
		p, wait, err = d.HistoryPage(ctx, pgOwner, sid, seq-1, 500)
		if err != nil || wait || len(p.Items) != 1 || p.HasMore || p.Items[0].RunID != a.RunID {
			t.Fatal(p, wait, err)
		}
		b, err := json.Marshal(p.Items[0].Data)
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			Usage run.RecordedUsage `json:"recorded_usage"`
		}
		if err = json.Unmarshal(b, &got); err != nil || got.Usage.PromptTokens == nil || *got.Usage.PromptTokens != int64(i) || got.Usage.CompletionTokens == nil || *got.Usage.CompletionTokens != int64(i) {
			t.Fatal("cumulative or missing usage", string(b), err)
		}
	}
	if _, err := d.pool.ExecContext(ctx, `DELETE FROM `+d.schema+`.web_events WHERE session_id=$1 AND seq=3`, sid); err != nil {
		t.Fatal(err)
	}
	if p, _, err := d.HistoryPage(ctx, pgOwner, sid, 1, 5); !errors.Is(err, session.ErrCorrupt) || p.NextSeq != "" {
		t.Fatal("skipped gap", p, err)
	}
}
