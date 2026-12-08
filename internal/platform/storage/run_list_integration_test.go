//go:build linux || darwin

package storage

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
)

func TestPostgresRunListRecovery(t *testing.T) {
	d := postgresFixture(t)
	permit, _ := startedFixture(t, d)
	_, w, _, _ := createPGSession(t, d)
	sid := w.Journal.ID
	ctx := context.Background()
	list := func(pos *RunPosition, n int) ([]run.Snapshot, *RunPosition) {
		t.Helper()
		items, next, err := d.ListRuns(ctx, pgOwner, sid, pos, n)
		if err != nil {
			t.Fatal(err)
		}
		return items, next
	}
	if items, next := list(nil, 1); items == nil || len(items) != 0 || next != nil {
		t.Fatal("bad empty page")
	}
	a := acceptFixture(t, d, permit, pgOwner, sid, strings.Repeat("a", 16))
	b := acceptFixture(t, d, permit, pgOwner, sid, strings.Repeat("b", 16))
	ids := []string{a.RunID, b.RunID} // Tied historical keys and a database clock behind the newest creation.
	future := time.Now().UTC().Truncate(time.Microsecond).Add(5 * time.Minute)
	if _, err := d.pool.Exec(`UPDATE `+d.schema+`.web_runs SET created_at=$1 WHERE session_id=$2`, future, sid); err != nil {
		t.Fatal(err)
	}
	if err := d.pool.QueryRow(`SELECT id FROM `+d.schema+`.web_runs WHERE session_id=$1 ORDER BY id DESC LIMIT 1`, sid).Scan(&ids[0]); err != nil {
		t.Fatal(err)
	}
	if ids[0] == b.RunID {
		ids[1] = a.RunID
	}
	first, pos := list(nil, 1)
	if len(first) != 1 || pos == nil || first[0].ID != ids[0] || pos.High != future.UnixMicro() || pos.ID != ids[0] {
		t.Fatal("bad first page")
	}
	c := acceptFixture(t, d, permit, pgOwner, sid, strings.Repeat("c", 16))
	if _, err := d.CancelRun(ctx, pgOwner, ids[1]); err != nil {
		t.Fatal(err)
	}
	if _, err := d.pool.Exec(`UPDATE `+d.schema+`.web_sessions SET recovery_required=true WHERE id=$1`, sid); err != nil {
		t.Fatal(err)
	}
	second, end := list(pos, 1)
	if end != nil || len(second) != 1 || second[0].ID != ids[1] || second[0].Version != "2" || second[0].Status != run.Canceled || second[0].EventRange.StartSeq != nil || second[0].RecordedUsage.Completeness != "unknown" {
		t.Fatal("did not see only the canceled run")
	}
	current, end := list(nil, 100)
	if end != nil || len(current) != 3 || current[0].ID != c.RunID || !current[0].CreatedAt.After(future) || current[1].ID != ids[0] || current[1].Status != run.Queued || current[1].Version != "1" {
		t.Fatal("fresh scan mixed up run versions or missed a blocked queue entry")
	}
	history, waiting, err := d.HistoryPage(ctx, pgOwner, sid, 1, 100)
	if err != nil || waiting || history.NextSeq != "1" || history.HighWaterSeq != "1" || len(history.Items) != 0 {
		t.Fatal("state moved the content cursor", err)
	}
	for _, p := range []auth.Principal{{TenantID: pgOwner.TenantID, UserID: "other_user"}, {TenantID: "other_tenant", UserID: pgOwner.UserID}} {
		if items, next, err := d.ListRuns(ctx, p, sid, pos, 1); !errors.Is(err, workspace.ErrNotFound) || items != nil || next != nil {
			t.Fatal("disclosed foreign list", err)
		}
	}
}
