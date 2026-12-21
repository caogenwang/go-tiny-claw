package run

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/harness"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

type intervalModel string

func (m intervalModel) Generate(_ context.Context, _ []schema.Message, _ []schema.ToolDefinition) (*schema.Message, error) {
	return &schema.Message{Role: schema.RoleAssistant, Content: string(m)}, nil
}

func TestVerifyIntervalUsesOnlyCurrentRun(t *testing.T) {
	dir := t.TempDir()
	run := func(id, answer string) []session.Event {
		t.Helper()
		out, err := harness.Run(t.Context(), business.Business{Name: "interval-test"}, harness.Options{
			SessionID: "interval-session", RunID: id, WorkDir: dir, Model: "scripted", Provider: intervalModel(answer),
			Prompt: "test", MaxTurns: 3, MaxTokens: 8192, MaxDuration: 5 * time.Second,
			Verification: &harness.VerificationPlan{Kind: "json", RequiredKeys: []string{"kind"}},
		})
		if out != nil && out.Session != nil {
			defer func() {
				if err := out.Session.Close(); err != nil {
					t.Error(err)
				}
			}()
		}
		if err != nil || out == nil || out.Session == nil {
			t.Fatalf("harness failed: %v", err)
		}
		events, err := out.Session.Events(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return events
	}
	parent := run("route", `{"kind":"parent"}`)
	offset := len(parent)
	all := run("readonly", `{"kind":"child"}`)
	if len(all) <= offset {
		t.Fatal("child did not append committed events")
	}
	events := all[offset:]
	got, err := VerifyInterval(events, int64(offset), "readonly")
	if err != nil || got.Candidate != `{"kind":"child"}` || len(got.Receipts) != 0 {
		t.Fatalf("child verification = %+v, %v", got, err)
	}
	for _, tc := range []struct {
		name string
		run  string
		from int64
		rows []session.Event
	}{
		{"parent ID", "route", int64(offset), events},
		{"both runs", "readonly", 0, all},
		{"wrong bound", "readonly", int64(offset - 1), events},
		{"no end", "readonly", int64(offset), events[:len(events)-1]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := VerifyInterval(tc.rows, tc.from, tc.run); err == nil || got.Candidate != "" || len(got.Receipts) != 0 {
				t.Fatalf("verified wrong interval: %+v, %v", got, err)
			}
		})
	}
	modified := append([]session.Event(nil), events...)
	endEvent := &modified[len(modified)-2]
	var end session.TurnEnd
	if endEvent.Type != session.TypeTurnEnd || endEvent.Decode(&end) != nil || end.Verification == nil {
		t.Fatal("expected a verification receipt")
	}
	end.Verification.ActionSeq = int64(offset)
	endEvent.Data, err = json.Marshal(end)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyInterval(modified, int64(offset), "readonly"); !errors.Is(err, ErrUnverified) {
		t.Fatalf("accepted reference to other run: %v", err)
	}
}
