//go:build linux || darwin

package storage

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

func TestPostgresBusinessQueueExpiry(t *testing.T) {
	for _, mode := range []string{"disabled intake", "claim", "cancel first"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			d := postgresFixture(t)
			permit, root := startedFixture(t, d)
			limits := QueueLimits{1, 1, 1, 1}
			key := strings.Repeat("k", 16)
			s, err := d.CreateBusinessSession(ctx, permit, pgOwner, key, "", root, "fixture-model")
			if err != nil {
				t.Fatal(err)
			}
			accept := func() (AcceptedRun, error) {
				return d.AcceptBusinessRun(ctx, permit, pgOwner, s.ID, key, "fixture", "", "", limits)
			}
			a, err := accept()
			if err != nil {
				t.Fatal(err)
			}
			if c, err := d.ClaimNext(ctx, permit, ExecutionLimits{1, 1}); err != nil || c != nil {
				t.Fatal("chat-only worker claimed business work", err)
			}
			_, w, _, _ := createPGSession(t, d)
			chat := func() error {
				_, err := d.AcceptRun(ctx, permit, pgOwner, w.Journal.ID, key, "fixture", limits)
				return err
			}
			if err := chat(); !errors.Is(err, ErrQuota) {
				t.Fatal("business work did not reserve shared capacity", err)
			}
			// Move both copies of the deadline together without waiting two minutes.
			if err := changed(d.pool.ExecContext(ctx, `WITH b AS (
				UPDATE `+d.schema+`.web_business_budgets SET accepted_at=accepted_at-interval '3 minutes',deadline=deadline-interval '3 minutes'
				WHERE session_id=$1 RETURNING deadline)
				UPDATE `+d.schema+`.web_runs SET business_deadline=b.deadline FROM b WHERE id=$2`, s.ID, a.RunID)); err != nil {
				t.Fatal(err)
			}
			status, reason := run.Failed, "duration_budget"
			switch mode {
			case "cancel first":
				status, reason = run.Canceled, "user_canceled"
				if _, err := d.CancelRun(ctx, pgOwner, a.RunID); err != nil {
					t.Fatal(err)
				}
			case "claim":
				if c, err := d.ClaimNextWithBusiness(ctx, permit, ExecutionLimits{1, 1}); err != nil || c != nil {
					t.Fatal("expired task was claimed", err)
				}
			case "disabled intake":
				if err := d.ExpireBusinessQueue(ctx, permit); err != nil {
					t.Fatal(err)
				}
			}
			snap, result, err := d.GetRunDetail(ctx, pgOwner, a.RunID)
			if err != nil || result != nil || snap.Status != status || snap.Reason == nil || *snap.Reason != reason || snap.Version != "2" ||
				snap.StartedAt != nil || snap.FinishedAt == nil || snap.EventRange != (run.EventRange{}) || snap.RecordedUsage != (run.RecordedUsage{Completeness: "unknown"}) {
				t.Fatal("incorrect unclaimed terminal snapshot", snap, err)
			}
			if err := d.ExpireBusinessQueue(ctx, permit); err != nil {
				t.Fatal(err)
			}
			if got, err := d.CancelRun(ctx, pgOwner, a.RunID); err != nil || !reflect.DeepEqual(got, snap) {
				t.Fatal("later cancellation or sweep changed terminal state", got, err)
			}
			if list, _, err := d.ListRuns(ctx, pgOwner, s.ID, nil, 10); err != nil || len(list) != 1 || !reflect.DeepEqual(list[0], snap) {
				t.Fatal("list and detail disagree", err)
			}
			if rows, err := d.RunWindow(ctx, pgOwner, s.ID, nil); err != nil || len(rows) != 1 || !reflect.DeepEqual(rows[0].Snapshot, &snap) {
				t.Fatal("live window and detail disagree", err)
			}
			var turns, events, leases int
			if err := d.pool.QueryRowContext(ctx, `SELECT turn,
				(SELECT count(*) FROM `+d.schema+`.web_events WHERE session_id=$1),
				(SELECT count(*) FROM `+d.schema+`.web_business_allocations WHERE session_id=$1)
				FROM `+d.schema+`.web_queue_guard WHERE singleton`, s.ID).Scan(&turns, &events, &leases); err != nil || turns != 0 || events != 1 || leases != 0 {
				t.Fatal("unclaimed task consumed a turn, wrote events or allocated workspace", turns, events, leases, err)
			}
			if replay, err := accept(); err != nil || !replay.Replayed || !bytes.Equal(replay.Response, a.Response) {
				t.Fatal("original queued acceptance lost", err)
			}
			if err := chat(); err != nil {
				t.Fatal("terminal task did not release shared capacity", err)
			}
		})
	}
}

func TestPostgresChatCannotReportBusinessQueueExpiry(t *testing.T) {
	d := postgresFixture(t)
	permit, _ := startedFixture(t, d)
	_, w, _, _ := createPGSession(t, d)
	a := acceptFixture(t, d, permit, pgOwner, w.Journal.ID, strings.Repeat("k", 16))
	if err := changed(d.pool.ExecContext(t.Context(), `UPDATE `+d.schema+`.web_runs SET status='failed',reason='duration_budget',finished_at=clock_timestamp() WHERE id=$1`, a.RunID)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.GetRun(t.Context(), pgOwner, a.RunID); !errors.Is(err, session.ErrCorrupt) {
		t.Fatal("reported unclaimed chat failure as business expiry", err)
	}
}
