//go:build linux || darwin

package storage

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

func TestPostgresBusinessSelectionRegrant(t *testing.T) {
	ctx := t.Context()
	d := postgresFixture(t)
	permit, root := startedFixture(t, d)
	g := BusinessGrant{Capability: "receipt", ResourceKey: "case.1", GrantVersion: 1, ResourceVersion: "v1", PolicyVersion: "p1"}
	if _, err := d.pool.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_business_grants
 (tenant_id,user_id,capability,resource_key,allowed,grant_version,resource_version,policy_version)
 VALUES ($1,$2,$3,$4,true,$5,$6,$7)`, pgOwner.TenantID, pgOwner.UserID, g.Capability, g.ResourceKey, g.GrantVersion, g.ResourceVersion, g.PolicyVersion); err != nil {
		t.Fatal(err)
	}
	other := pgOwner
	other.UserID = "fixture_other"
	if list, err := d.ListBusinessGrants(ctx, other, g.Capability); err != nil || len(list) != 0 {
		t.Fatal("cross-user list", err)
	}
	list, err := d.ListBusinessGrants(ctx, pgOwner, g.Capability)
	if err != nil || len(list) != 1 || list[0] != g {
		t.Fatal("missing grant", err)
	}
	key := strings.Repeat("k", 16)
	s, err := d.CreateBusinessSession(ctx, permit, pgOwner, key, "", root, "fixture-model")
	if err != nil {
		t.Fatal(err)
	}
	accept := func(ref string) (AcceptedRun, error) {
		return d.AcceptBusinessRun(ctx, permit, pgOwner, s.ID, key, "fixture", ref, "", "fixture-model", QueueLimits{1, 1, 1, 1})
	}
	ref := g.Reference(pgOwner)
	if _, err := d.AcceptBusinessRun(ctx, permit, pgOwner, s.ID, key, "fixture", ref, "", "different-model", QueueLimits{1, 1, 1, 1}); !errors.Is(err, ErrBusinessContext) {
		t.Fatal("unused session changed model", err)
	}
	a, err := accept(ref)
	if err != nil || a.Replayed {
		t.Fatal("not accepted", err)
	}
	for _, allowed := range []bool{false, true} {
		if err := changed(d.pool.ExecContext(ctx, `UPDATE `+d.schema+`.web_business_grants SET allowed=$1,grant_version=grant_version+1 WHERE tenant_id=$2 AND user_id=$3 AND capability=$4 AND resource_key=$5`, allowed, pgOwner.TenantID, pgOwner.UserID, g.Capability, g.ResourceKey)); err != nil {
			t.Fatal(err)
		}
		if ok, err := d.BusinessGrantCurrent(ctx, pgOwner, g); err != nil || ok {
			t.Fatal("old grant revived", err)
		}
		if replay, err := accept(ref); err != nil || !replay.Replayed || replay.RunID != a.RunID || !bytes.Equal(replay.Response, a.Response) {
			t.Fatal("replay changed", err)
		}
	}
	list, err = d.ListBusinessGrants(ctx, pgOwner, g.Capability)
	if err != nil || len(list) != 1 || list[0].Reference(pgOwner) == ref {
		t.Fatal("regrant did not rotate reference", err)
	}
	if _, err := accept(list[0].Reference(pgOwner)); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatal("changed request replayed", err)
	}
	claim, err := d.ClaimNextWithBusiness(ctx, permit, ExecutionLimits{1, 1})
	if err != nil || claim == nil || claim.Business == nil || claim.Business.Authorized || claim.Business.Grant != g || !claim.Business.SelectionRequested {
		t.Fatal("frozen grant not preserved", err)
	}
}

func TestPostgresBusinessRestartRequiresReconciliation(t *testing.T) {
	ctx := t.Context()
	d := postgresFixture(t)
	permit, root := startedFixture(t, d)
	const key, model = "fixture-restart-key", "fixture-model"
	s, err := d.CreateBusinessSession(ctx, permit, pgOwner, key, "", root, model)
	if err != nil {
		t.Fatal(err)
	}
	a, err := d.AcceptBusinessRun(ctx, permit, pgOwner, s.ID, key, "fixture", "", "", model, fixtureQueueLimits)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.BusinessStartup(ctx, permit, root, model, true); err != nil {
		t.Fatal("queued work should be resumable", err)
	}
	c, err := d.ClaimNextWithBusiness(ctx, permit, ExecutionLimits{1, 1})
	if err != nil || c == nil || c.Business == nil || c.Binding.RunID != a.RunID {
		t.Fatal("missing claimed business run", err)
	}
	// Simulate losing the instance before the executor confirms cleanup.
	if err := permit.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := scheduler.Acquire(root, "fixture-deployment", "fixture-machine")
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if err := d.StartInstance(ctx, next); err != nil {
		t.Fatal(err)
	}
	if err := d.BusinessStartup(ctx, next, root, model, true); !errors.Is(err, workspace.ErrReconcile) {
		t.Fatal("startup must refuse unresolved allocations", err)
	}
	var retained bool
	err = d.pool.QueryRowContext(ctx, `SELECT r.status='interrupted' AND r.reason='executor_lost' AND s.recovery_required
		FROM `+d.schema+`.web_business_allocations a JOIN `+d.schema+`.web_runs r ON r.id=a.run_id
		JOIN `+d.schema+`.web_sessions s ON s.id=r.session_id WHERE a.id=$1 AND r.id=$2`, c.Business.AllocationID, a.RunID).Scan(&retained)
	if err != nil || !retained {
		t.Fatal("missing interruption or retained allocation", err)
	}
}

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
				return d.AcceptBusinessRun(ctx, permit, pgOwner, s.ID, key, "fixture", "", "", "fixture-model", limits)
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
			// Age the full timeline together: a queue timeout cannot predate its deadline.
			if err := changed(d.pool.ExecContext(ctx, `WITH b AS (
			 UPDATE `+d.schema+`.web_business_budgets SET accepted_at=accepted_at-interval '25 hours',deadline=deadline-interval '25 hours' WHERE session_id=$1 RETURNING deadline)
			 UPDATE `+d.schema+`.web_runs SET created_at=created_at-interval '25 hours',finished_at=finished_at-interval '25 hours',business_deadline=b.deadline FROM b WHERE id=$2`, s.ID, a.RunID)); err != nil {
				t.Fatal(err)
			}
			want, err := d.GetRun(ctx, pgOwner, a.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if id, err := d.ArchiveBusiness(ctx, permit); err != nil || id != s.ID {
				t.Fatal("unclaimed archival", err)
			}
			if got, err := d.GetRun(ctx, pgOwner, a.RunID); err != nil || !reflect.DeepEqual(got, want) {
				t.Fatal("archived unclaimed result changed", err)
			}
			if err := changed(d.pool.ExecContext(ctx, `UPDATE `+d.schema+`.web_business_usage SET run_version=run_version+1 WHERE run_id=$1`, a.RunID)); err != nil {
				t.Fatal(err)
			}
			if _, _, err := d.ListRuns(ctx, pgOwner, s.ID, nil, 10); !errors.Is(err, session.ErrCorrupt) {
				t.Fatal("list ignored invalid frozen usage", err)
			}
			if _, err := d.RunWindow(ctx, pgOwner, s.ID, nil); !errors.Is(err, session.ErrCorrupt) {
				t.Fatal("window ignored invalid frozen usage", err)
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
