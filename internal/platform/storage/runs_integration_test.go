//go:build linux || darwin

package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	platformrun "github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

var fixtureQueueLimits = QueueLimits{100, 50, 30, 20}

func privatePermitRootFixture(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	return root
}

func startedFixture(t *testing.T, d *DB) (*scheduler.Permit, string) {
	t.Helper()
	root := privatePermitRootFixture(t)
	p, err := scheduler.Acquire(root, "fixture-deployment", "fixture-machine")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	if err := d.StartInstance(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	return p, root
}

func acceptFixture(t *testing.T, d *DB, permit *scheduler.Permit, owner auth.Principal, sid, key string) AcceptedRun {
	t.Helper()
	a, err := d.AcceptRun(context.Background(), permit, owner, sid, key, "fixture task", fixtureQueueLimits)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestPostgresRunAcceptanceConcurrentReplayAndQuota(t *testing.T) {
	d := postgresFixture(t)
	permit, _ := startedFixture(t, d)
	_, w, _, _ := createPGSession(t, d)
	key := strings.Repeat("k", 16)
	const count = 12
	results := make(chan AcceptedRun, count)
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, err := d.AcceptRun(context.Background(), permit, pgOwner, w.Journal.ID, key, "task", QueueLimits{1, 1, 1, 1})
			if err != nil {
				t.Error(err)
				return
			}
			results <- a
		}()
	}
	wg.Wait()
	close(results)
	var first AcceptedRun
	creators, responses := 0, 0
	for a := range results {
		responses++
		if first.RunID == "" {
			first = a
		}
		if first.RunID != a.RunID || string(first.Response) != string(a.Response) {
			t.Fatal("duplicate acceptance")
		}
		if !a.Replayed {
			creators++
		}
	}
	if creators != 1 || responses != count {
		t.Fatal(creators, responses)
	}
	if _, err := d.AcceptRun(context.Background(), permit, pgOwner, w.Journal.ID, key, "different task", fixtureQueueLimits); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatal(err)
	}
	if _, err := d.AcceptRun(context.Background(), permit, pgOwner, w.Journal.ID, strings.Repeat("n", 16), "task", QueueLimits{1, 1, 1, 1}); !errors.Is(err, ErrQuota) {
		t.Fatal(err)
	}
	other := auth.Principal{TenantID: pgOwner.TenantID, UserID: "another_user"}
	if _, err := d.GetRun(context.Background(), other, first.RunID); !errors.Is(err, workspace.ErrNotFound) {
		t.Fatal("ownership bypass", err)
	}
	globalOwner := auth.Principal{TenantID: "quota_other_tenant", UserID: "quota_other_user"}
	_, globalWorkspace, _, _ := createPGSessionForOwner(t, d, globalOwner)
	if _, err := d.AcceptRun(context.Background(), permit, globalOwner, globalWorkspace.Journal.ID, strings.Repeat("q", 16), "task", QueueLimits{1, 1, 1, 1}); !errors.Is(err, ErrOverload) {
		t.Fatal("global capacity bypassed", err)
	}
	s, err := d.CancelRun(context.Background(), pgOwner, first.RunID)
	if err != nil || s.Status != platformrun.Canceled || s.Version != "2" || s.EventRange.BeforeSeq != nil {
		t.Fatal(s, err)
	}
	repeated, err := d.CancelRun(context.Background(), pgOwner, first.RunID)
	if err != nil || repeated.Version != s.Version {
		t.Fatal("repeat cancellation changed version", repeated, err)
	}
	if _, err := d.AcceptRun(context.Background(), permit, pgOwner, w.Journal.ID, strings.Repeat("n", 16), "task", QueueLimits{1, 1, 1, 1}); err != nil {
		t.Fatal("canceled task leaked quota", err)
	}
}

func TestPostgresExpiredAcceptanceCreatesNewTaskWithoutChangingOldRun(t *testing.T) {
	d := postgresFixture(t)
	permit, _ := startedFixture(t, d)
	_, w, _, _ := createPGSession(t, d)
	key := strings.Repeat("x", 16)
	first := acceptFixture(t, d, permit, pgOwner, w.Journal.ID, key)
	if err := changed(d.pool.Exec(`UPDATE `+d.schema+`.web_run_acceptances SET accepted_at=clock_timestamp()-interval '25 hours' WHERE tenant_id=$1 AND user_id=$2 AND session_id=$3 AND idempotency_key=$4`, pgOwner.TenantID, pgOwner.UserID, w.Journal.ID, key)); err != nil {
		t.Fatal(err)
	}
	next, err := d.AcceptRun(context.Background(), permit, pgOwner, w.Journal.ID, key, "new task", fixtureQueueLimits)
	if err != nil || next.Replayed || next.RunID == first.RunID || next.RunID == "" {
		t.Fatal("expired key did not create a new task", next, err)
	}
	old, err := d.GetRun(context.Background(), pgOwner, first.RunID)
	if err != nil || old.Status != platformrun.Queued || old.Version != "1" {
		t.Fatal("old task changed", old, err)
	}
	replay, err := d.AcceptRun(context.Background(), permit, pgOwner, w.Journal.ID, key, "new task", fixtureQueueLimits)
	if err != nil || !replay.Replayed || replay.RunID != next.RunID || string(replay.Response) != string(next.Response) {
		t.Fatal("new acceptance was not retained", replay, err)
	}
	if _, err := d.AcceptRun(context.Background(), permit, pgOwner, w.Journal.ID, key, "fixture task", fixtureQueueLimits); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatal("new fingerprint was overwritten", err)
	}
}

func TestPostgresAcceptanceFailureRollsBackTaskAndKey(t *testing.T) {
	d := postgresFixture(t)
	permit, _ := startedFixture(t, d)
	_, w, _, _ := createPGSession(t, d)
	_, err := d.pool.Exec(`CREATE FUNCTION ` + d.schema + `.reject_acceptance() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'fixture acceptance failure'; END $$; CREATE TRIGGER reject_acceptance BEFORE INSERT ON ` + d.schema + `.web_run_acceptances FOR EACH ROW EXECUTE FUNCTION ` + d.schema + `.reject_acceptance()`)
	if err != nil {
		t.Fatal(err)
	}
	key := strings.Repeat("r", 16)
	if a, err := d.AcceptRun(context.Background(), permit, pgOwner, w.Journal.ID, key, "task", fixtureQueueLimits); err == nil || a.RunID != "" {
		t.Fatal("failed commit acknowledged", a, err)
	}
	var tasks, receipts int
	if err := d.pool.QueryRow(`SELECT (SELECT count(*) FROM `+d.schema+`.web_runs),(SELECT count(*) FROM `+d.schema+`.web_run_acceptances)`).Scan(&tasks, &receipts); err != nil || tasks != 0 || receipts != 0 {
		t.Fatal(tasks, receipts, err)
	}
	if _, err := d.pool.Exec(`DROP TRIGGER reject_acceptance ON ` + d.schema + `.web_run_acceptances`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.AcceptRun(context.Background(), permit, pgOwner, w.Journal.ID, key, "task", fixtureQueueLimits); err != nil {
		t.Fatal("unaccepted key consumed", err)
	}
}

func TestPostgresClaimFairnessFIFOAndExecutionCancellation(t *testing.T) {
	d := postgresFixture(t)
	permit, _ := startedFixture(t, d)
	_, a1, _, _ := createPGSession(t, d)
	_, a2, _, _ := createPGSession(t, d)
	bOwner := auth.Principal{TenantID: "another_tenant", UserID: "another_user"}
	_, b1, _, _ := createPGSessionForOwner(t, d, bOwner)
	first := acceptFixture(t, d, permit, pgOwner, a1.Journal.ID, strings.Repeat("a", 16))
	second := acceptFixture(t, d, permit, pgOwner, a1.Journal.ID, strings.Repeat("b", 16))
	acceptFixture(t, d, permit, pgOwner, a2.Journal.ID, strings.Repeat("c", 16))
	other := acceptFixture(t, d, permit, bOwner, b1.Journal.ID, strings.Repeat("d", 16))
	limits := ExecutionLimits{3, 2}
	c, err := d.ClaimNext(context.Background(), permit, limits)
	if err != nil || c == nil || c.Binding.RunID != first.RunID {
		t.Fatal(c, err)
	}
	store, err := d.OpenEventStore(context.Background(), c.Owner, c.SessionID, &c.Binding)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.Append(context.Background(), 1, session.TypeUserMessage, session.UserMessage{Content: "committed"}); err != nil {
		t.Fatal(err)
	}
	if err := d.StartInstance(context.Background(), permit); err != nil {
		t.Fatal("repeat registration interrupted current executor", err)
	}
	snap, err := d.CancelRun(context.Background(), pgOwner, first.RunID)
	if err != nil || snap.Status != platformrun.CancelRequested || snap.EventRange.StartSeq == nil || snap.Version != "4" {
		t.Fatal(snap, err)
	}
	repeat, err := d.CancelRun(context.Background(), pgOwner, first.RunID)
	if err != nil || repeat.Version != snap.Version {
		t.Fatal(repeat, err)
	}
	c, err = d.ClaimNext(context.Background(), permit, limits)
	if err != nil || c == nil || c.Binding.RunID != other.RunID {
		t.Fatal("busy tenant starved another tenant", c, err)
	}
	c, err = d.ClaimNext(context.Background(), permit, limits)
	if err != nil || c == nil || c.Binding.RunID == second.RunID {
		t.Fatal("next same-session task started before close", c, err)
	}
	if c, err := d.ClaimNext(context.Background(), permit, limits); err != nil || c != nil {
		t.Fatal("global execution cap bypassed", c, err)
	}
}

func TestPostgresRestartInterruptsKnownExecutorAndBlocksNewTasks(t *testing.T) {
	d := postgresFixture(t)
	permit, root := startedFixture(t, d)
	_, w, _, _ := createPGSession(t, d)
	first := acceptFixture(t, d, permit, pgOwner, w.Journal.ID, strings.Repeat("e", 16))
	queued := acceptFixture(t, d, permit, pgOwner, w.Journal.ID, strings.Repeat("f", 16))
	c, err := d.ClaimNext(context.Background(), permit, ExecutionLimits{2, 2})
	if err != nil || c == nil {
		t.Fatal(c, err)
	}
	store, err := d.OpenEventStore(context.Background(), pgOwner, w.Journal.ID, &c.Binding)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Append(context.Background(), 1, session.TypeUserMessage, session.UserMessage{Content: "confirmed prefix"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := d.CancelRun(context.Background(), pgOwner, first.RunID); err != nil {
		t.Fatal(err)
	}
	// All fixture handles are closed BEFORE releasing the old local permit. This
	// is a simulated lifecycle, not an actual Web-process crash/restart test.
	if err := permit.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := scheduler.Acquire(root, "fixture-deployment", "fixture-machine")
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if err := d.StartInstance(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	snap, err := d.GetRun(context.Background(), pgOwner, first.RunID)
	if err != nil || snap.Status != platformrun.Interrupted || *snap.Reason != "executor_lost" || *snap.EventRange.EndSeq != "2" {
		t.Fatal(snap, err)
	}
	if c, err := d.ClaimNext(context.Background(), next, ExecutionLimits{2, 2}); err != nil || c != nil {
		t.Fatal("blocked queue was executed", c, err)
	}
	if _, err := d.AcceptRun(context.Background(), next, pgOwner, w.Journal.ID, strings.Repeat("g", 16), "task", fixtureQueueLimits); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatal(err)
	}
	if replay, err := d.AcceptRun(context.Background(), next, pgOwner, w.Journal.ID, strings.Repeat("e", 16), "fixture task", fixtureQueueLimits); err != nil || replay.RunID != first.RunID || string(replay.Response) != string(first.Response) {
		t.Fatal("accepted key replay blocked", replay, err)
	}
	if snap, err := d.CancelRun(context.Background(), pgOwner, queued.RunID); err != nil || snap.Status != platformrun.Canceled {
		t.Fatal("blocked queue cannot be canceled", snap, err)
	}
}

func TestPostgresOutputAuthorization(t *testing.T) {
	ctx := context.Background()
	d := postgresFixture(t)
	permit, _ := startedFixture(t, d)
	_, w, _, _ := createPGSession(t, d)
	sid := w.Journal.ID
	check := func(owner auth.Principal, rid string, want error) {
		t.Helper()
		j, err := d.OutputAuthorization(ctx, owner, rid)
		if !errors.Is(err, want) || (err == nil && !sameJournal(j, w.Journal)) || (err != nil && j != (workspace.Journal{})) {
			t.Fatal("unexpected output authority", err, "want", want)
		}
	}
	queued := acceptFixture(t, d, permit, pgOwner, sid, strings.Repeat("q", 16))
	check(pgOwner, queued.RunID, workspace.ErrNotFound)
	if _, err := d.CancelRun(ctx, pgOwner, queued.RunID); err != nil {
		t.Fatal(err)
	}
	check(pgOwner, queued.RunID, workspace.ErrNotFound) // terminal but never claimed
	claimed := acceptFixture(t, d, permit, pgOwner, sid, strings.Repeat("a", 16))
	claim, err := d.ClaimNext(ctx, permit, ExecutionLimits{1, 1})
	if err != nil || claim == nil || claim.Binding.RunID != claimed.RunID {
		t.Fatal(claim, err)
	}
	check(pgOwner, claimed.RunID, workspace.ErrNotFound)
	if _, err := d.CancelRun(ctx, pgOwner, claimed.RunID); err != nil {
		t.Fatal(err)
	}
	check(pgOwner, claimed.RunID, workspace.ErrNotFound)
	if _, err := d.FinalizeRun(ctx, permit, pgOwner, sid, claim.Binding, platformrun.CompletionEvidence{ExecutorStopped: true, CloseConfirmed: true, UserCanceled: true}); err != nil {
		t.Fatal(err)
	}
	check(pgOwner, claimed.RunID, nil)
	check(auth.Principal{TenantID: pgOwner.TenantID, UserID: "other_user"}, claimed.RunID, workspace.ErrNotFound)
	check(auth.Principal{TenantID: "other_tenant", UserID: pgOwner.UserID}, claimed.RunID, workspace.ErrNotFound)
	if _, err := d.pool.ExecContext(ctx, `UPDATE `+d.schema+`.web_sessions SET corpus_version='changed' WHERE id=$1`, sid); err != nil {
		t.Fatal(err)
	}
	check(pgOwner, claimed.RunID, workspace.ErrReconcile)
}

func TestPostgresStartupTraceAuthority(t *testing.T) {
	ctx := context.Background()
	d := postgresFixture(t)
	old, root := startedFixture(t, d)
	_, w, _, _ := createPGSession(t, d)
	sid := w.Journal.ID
	accepted := acceptFixture(t, d, old, pgOwner, sid, strings.Repeat("a", 16))
	a := workspace.TraceAllocation{Owner: pgOwner, RunID: accepted.RunID, SessionID: sid}
	check := func(p *scheduler.Permit, alloc workspace.TraceAllocation, want error) {
		t.Helper()
		ok, err := d.ConfirmPriorTrace(ctx, p, alloc)
		if ok != (want == nil) || !errors.Is(err, want) {
			t.Fatal("unexpected startup authority", ok, err, "want", want)
		}
	}
	check(old, a, workspace.ErrReconcile) // Queued, never claimed.
	claim, err := d.ClaimNext(ctx, old, ExecutionLimits{1, 1})
	if err != nil || claim == nil || claim.Binding.RunID != a.RunID {
		t.Fatal(claim, err)
	}
	check(old, a, workspace.ErrReconcile) // Running.
	if _, err := d.CancelRun(ctx, pgOwner, a.RunID); err != nil {
		t.Fatal(err)
	}
	check(old, a, workspace.ErrReconcile) // Cancellation is not execution stop.
	if _, err := d.FinalizeRun(ctx, old, pgOwner, sid, claim.Binding, platformrun.CompletionEvidence{ExecutorStopped: true, CloseConfirmed: true, UserCanceled: true}); err != nil {
		t.Fatal(err)
	}
	check(old, a, scheduler.ErrUnknownExecutor) // Terminal, but this instance executed it.
	queued := acceptFixture(t, d, old, pgOwner, sid, strings.Repeat("b", 16))
	if _, err := d.CancelRun(ctx, pgOwner, queued.RunID); err != nil {
		t.Fatal(err)
	}
	lost := acceptFixture(t, d, old, pgOwner, sid, strings.Repeat("c", 16))
	claim, err = d.ClaimNext(ctx, old, ExecutionLimits{1, 1})
	if err != nil || claim == nil || claim.Binding.RunID != lost.RunID {
		t.Fatal(claim, err)
	}
	if err := old.Close(); err != nil { // No real executor was launched in this fixture.
		t.Fatal(err)
	}
	check(old, a, scheduler.ErrPermitLost)
	next, err := scheduler.Acquire(root, "fixture-deployment", "fixture-machine")
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	check(next, a, scheduler.ErrPermitLost) // Flock without DB registration is insufficient.
	if err := d.StartInstance(ctx, next); err != nil {
		t.Fatal(err)
	}
	check(next, a, nil)
	recovered := a
	recovered.RunID = lost.RunID
	check(next, recovered, nil) // Old running row was durably interrupted by StartInstance.
	wrong := a
	wrong.Owner.UserID = "foreign_user"
	check(next, wrong, workspace.ErrNotFound)
	wrong = a
	wrong.SessionID = "s_foreign001"
	check(next, wrong, workspace.ErrReconcile)
	wrong = a
	wrong.RunID = queued.RunID
	check(next, wrong, workspace.ErrReconcile) // Terminal, but no execution ever existed.
	if err := changed(d.pool.ExecContext(ctx, `UPDATE `+d.schema+`.web_runs SET deployment_id='other' WHERE id=$1`, a.RunID)); err != nil {
		t.Fatal(err)
	}
	check(next, a, scheduler.ErrUnknownExecutor)
}

func TestPostgresRejectsUnknownPermitAndExecutor(t *testing.T) {
	d := postgresFixture(t)
	permit, root := startedFixture(t, d)
	otherRoot := privatePermitRootFixture(t)
	other, err := scheduler.Acquire(otherRoot, "fixture-deployment", "fixture-machine")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := d.StartInstance(context.Background(), other); !errors.Is(err, scheduler.ErrUnknownExecutor) {
		t.Fatal("different state root took over", err)
	}
	_, w, _, _ := createPGSession(t, d)
	b := boundRun(t, d, w.Journal.ID, "r_unknown_owner1")
	_ = b // A deliberately unknown DB executor fixture, never executed.
	if err := d.StartInstance(context.Background(), permit); !errors.Is(err, scheduler.ErrUnknownExecutor) {
		t.Fatal("repeat registration ignored unknown executor", err)
	}
	if err := permit.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := scheduler.Acquire(root, "fixture-deployment", "fixture-machine")
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if err := d.StartInstance(context.Background(), next); !errors.Is(err, scheduler.ErrUnknownExecutor) {
		t.Fatal("unknown active executor adopted", err)
	}
	// A different machine is rejected already at the fixed local permit file;
	// different lock identity above is rejected by the database registration.
	var status string
	if err := d.pool.QueryRow(`SELECT status FROM ` + d.schema + `.web_runs WHERE id='r_unknown_owner1'`).Scan(&status); err != nil || status != "running" {
		t.Fatal("unknown executor rewritten", status, err)
	}
	if _, err := os.Stat(w.WorkDir); err != nil {
		t.Fatal("workspace changed", err)
	}
}

func TestPostgresFinalizeUsesCurrentRunAndFreezesTerminal(t *testing.T) {
	d := postgresFixture(t)
	permit, _ := startedFixture(t, d)
	_, w, _, _ := createPGSession(t, d)
	first := acceptFixture(t, d, permit, pgOwner, w.Journal.ID, strings.Repeat("s", 16))
	second := acceptFixture(t, d, permit, pgOwner, w.Journal.ID, strings.Repeat("t", 16))
	c, err := d.ClaimNext(context.Background(), permit, ExecutionLimits{2, 2})
	if err != nil || c == nil {
		t.Fatal(c, err)
	}
	if _, err := d.FinalizeRun(context.Background(), permit, pgOwner, c.SessionID, c.Binding, platformrun.CompletionEvidence{}); !errors.Is(err, platformrun.ErrExecutionStillRunning) {
		t.Fatal("active executor finalized", err)
	}
	store, err := d.OpenEventStore(context.Background(), pgOwner, c.SessionID, &c.Binding)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := session.OpenWithStore(context.Background(), store)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := sess.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := sess.AppendTurnStart(1); err != nil {
		t.Fatal(err)
	}
	if err := sess.AppendUserMessage("fixture input"); err != nil {
		t.Fatal(err)
	}
	if err := sess.AppendTurnEnd(1, session.ReasonModelStopped); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.AppendSessionEnd(session.ReasonModelStopped); err != nil {
		t.Fatal(err)
	}
	if err := sess.Close(); err != nil {
		t.Fatal(err)
	}
	// This evidence is collected from fixture handles, not a real harness/model.
	evidence := platformrun.CompletionEvidence{ExecutorStopped: true, CloseConfirmed: true}
	snap, err := d.FinalizeRun(context.Background(), permit, pgOwner, c.SessionID, c.Binding, evidence)
	if err != nil || snap.ID != first.RunID || snap.Status != platformrun.Succeeded {
		t.Fatal(snap, err)
	}
	late, err := d.CancelRun(context.Background(), pgOwner, first.RunID)
	if err != nil || late.Status != snap.Status || late.Version != snap.Version {
		t.Fatal("late cancellation overwrote terminal", late, err)
	}
	c, err = d.ClaimNext(context.Background(), permit, ExecutionLimits{2, 2})
	if err != nil || c == nil || c.Binding.RunID != second.RunID {
		t.Fatal(c, err)
	}
	// No events in this run: the preceding run's session/end cannot imply success.
	snap, err = d.FinalizeRun(context.Background(), permit, pgOwner, c.SessionID, c.Binding, evidence)
	if err != nil || snap.Status != platformrun.Interrupted || snap.EventRange.StartSeq != nil {
		t.Fatal("previous ending reused", snap, err)
	}
}

func TestPostgresIncrementalMigrationFromOne(t *testing.T) {
	d := postgresFixture(t)
	name := strings.Trim(d.schema, `"`) + "_legacy"
	legacy, err := New(d.pool, name, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.pool.Exec(`CREATE SCHEMA ` + legacy.schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := d.pool.ExecContext(ctx, `DROP SCHEMA `+legacy.schema+` CASCADE`); err != nil {
			t.Error("legacy test schema cleanup", err)
		}
	})
	checksum, _ := migrationChecksum(1)
	if _, err := d.pool.Exec(`CREATE TABLE ` + legacy.schema + `.web_schema (singleton boolean PRIMARY KEY CHECK(singleton),version integer NOT NULL,checksum text NOT NULL);` + strings.ReplaceAll(migrationOne, "{{schema}}", legacy.schema)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.pool.Exec(`INSERT INTO `+legacy.schema+`.web_schema VALUES(true,1,$1)`, checksum); err != nil {
		t.Fatal(err)
	}
	if err := legacy.CheckVersion(context.Background()); !errors.Is(err, ErrMigration) {
		t.Fatal("old schema accepted at runtime", err)
	}
	// The collision is created only in this test's new schema. Migration must
	// neither adopt it nor leave earlier ALTER statements or metadata committed.
	if _, err := d.pool.Exec(`CREATE TABLE ` + legacy.schema + `.web_queue_guard (fixture integer)`); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Migrate(context.Background()); err == nil {
		t.Fatal("existing object adopted")
	}
	var version int
	var stored string
	if err := d.pool.QueryRow(`SELECT version,checksum FROM `+legacy.schema+`.web_schema WHERE singleton=true`).Scan(&version, &stored); err != nil || version != 1 || stored != checksum {
		t.Fatal("failed migration advanced metadata", version, stored, err)
	}
	var promptColumn bool
	if err := d.pool.QueryRow(`SELECT EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema=$1 AND table_name='web_runs' AND column_name='prompt')`, name).Scan(&promptColumn); err != nil || promptColumn {
		t.Fatal("failed migration retained partial DDL", promptColumn, err)
	}
	if _, err := d.pool.Exec(`DROP TABLE ` + legacy.schema + `.web_queue_guard`); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := legacy.CheckVersion(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Migrate(context.Background()); err != nil {
		t.Fatal("repeat migration", err)
	}
}
