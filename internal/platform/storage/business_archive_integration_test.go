//go:build linux || darwin

package storage

import (
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/platform/replay"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

func TestPostgresBusinessArchive(t *testing.T) {
	ctx := t.Context()
	d := postgresFixture(t)
	permit, root := startedFixture(t, d)
	const key = "archive_pair_key_01"
	create := func() (SessionDTO, error) {
		return d.CreateBusinessSession(ctx, permit, pgOwner, key, "", root, "fixture-model")
	}
	s, err := create()
	if err != nil {
		t.Fatal(err)
	}
	accept := func() (AcceptedRun, error) {
		return d.AcceptBusinessRun(ctx, permit, pgOwner, s.ID, key, "fixture", "", "", "fixture-model", fixtureQueueLimits)
	}
	a, err := accept()
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.pool.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	sweep := func(want string) {
		t.Helper()
		if got, err := d.ArchiveBusiness(ctx, permit); err != nil || got != want {
			t.Fatal("wrong archival candidate", got == want, err)
		}
	}
	var head int64
	var before []run.Snapshot
	for i, candidate := range []*BusinessCandidate{
		{Capability: "fixture", CapabilityVersion: 1, Kind: "routed", ChildPrompt: "read fixture", Binding: []byte(`{"id":1}`)},
		{Capability: "fixture", CapabilityVersion: 1, Kind: "fixture_result", Data: []byte(`{"mock":true}`), Preparation: []byte(`{"private":true}`)},
	} {
		c, err := d.ClaimNextWithBusiness(ctx, permit, ExecutionLimits{2, 2})
		if err != nil || c == nil {
			t.Fatal("claim", err)
		}
		head = appendBusinessEnding(t, d, c)
		if i == 1 {
			exec(`UPDATE `+d.schema+`.web_events SET data=convert_to('{"phase":"action","content":"fixture","usage":{"prompt_tokens":0,"completion_tokens":0}}','UTF8') WHERE run_id=$1 AND event_type='assistant/message'`, c.Binding.RunID)
		}
		if _, err = d.FinalizeBusinessRun(ctx, permit, *c, run.CompletionEvidence{ExecutorStopped: true, CloseConfirmed: true}, head, candidate); err != nil {
			t.Fatal(err)
		}
		exec(`UPDATE `+d.schema+`.web_runs SET finished_at=clock_timestamp()-interval '25 hours' WHERE id=$1`, c.Binding.RunID)
		sweep("") // Unreleased allocation, including after a terminal commit.
		if err = d.ReleaseBusinessAllocation(ctx, permit, *c); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			sweep("")
		} // Queued child protects its parent.
		snap, err := d.GetRun(ctx, pgOwner, c.Binding.RunID)
		if err != nil {
			t.Fatal(err)
		}
		before = append(before, snap)
	}
	if before[0].RecordedUsage.Completeness != "unknown" || before[1].RecordedUsage.Completeness != "partial" || *before[1].RecordedUsage.PromptTokens != 0 {
		t.Fatal("wrong raw usage")
	}
	exec(`UPDATE `+d.schema+`.web_sessions SET recovery_required=true WHERE id=$1`, s.ID)
	sweep("")
	exec(`UPDATE `+d.schema+`.web_sessions SET recovery_required=false WHERE id=$1`, s.ID)
	// A masked projection must not allow an inconsistent stored link to pass.
	exec(`UPDATE `+d.schema+`.web_runs SET selection_requested=true WHERE id=$1`, a.RunID)
	exec(`UPDATE `+d.schema+`.web_business_results SET result=convert_to(replace(convert_from(result,'UTF8'),$2,'r_invalid'),'UTF8') WHERE run_id=$1`, a.RunID, before[1].ID)
	if _, err = d.ArchiveBusiness(ctx, permit); !errors.Is(err, session.ErrCorrupt) {
		t.Fatal("broken link hidden by unavailable result", err)
	}
	exec(`UPDATE `+d.schema+`.web_business_results SET result=convert_to(replace(convert_from(result,'UTF8'),'r_invalid',$2),'UTF8') WHERE run_id=$1`, a.RunID, before[1].ID)
	exec(`UPDATE `+d.schema+`.web_runs SET selection_requested=false WHERE id=$1`, a.RunID)
	exec(`ALTER TABLE ` + d.schema + `.web_business_budgets ADD CONSTRAINT archive_fixture CHECK(archived_at IS NULL)`)
	if _, err = d.ArchiveBusiness(ctx, permit); err == nil {
		t.Fatal("expected atomic rollback")
	}
	if _, _, err = d.HistoryPage(ctx, pgOwner, s.ID, 0, 100); err != nil {
		t.Fatal("rollback lost history", err)
	}
	exec(`ALTER TABLE ` + d.schema + `.web_business_budgets DROP CONSTRAINT archive_fixture`)
	if _, err = withLostBusinessACK(t, d).ArchiveBusiness(ctx, permit); !errors.Is(err, errLostBusinessACK) {
		t.Fatal("expected lost ACK", err)
	}
	sweep("")
	for _, want := range before {
		got, res, err := d.GetRunDetail(ctx, pgOwner, want.ID)
		if err != nil || res == nil || !reflect.DeepEqual(got, want) {
			t.Fatal("archived detail", err)
		}
		if u, err := d.RunUsage(ctx, pgOwner, want.ID); err != nil || !reflect.DeepEqual(u, want.RecordedUsage) {
			t.Fatal("usage changed", err)
		}
	}
	if rows, _, err := d.ListRuns(ctx, pgOwner, s.ID, nil, 10); err != nil || len(rows) != 2 {
		t.Fatal("list", err)
	}
	if rows, err := d.RunWindow(ctx, pgOwner, s.ID, nil); err != nil || len(rows) == 0 {
		t.Fatal("window", err)
	}
	for _, after := range []int64{0, 2, head, head + 1} {
		target := replay.ErrEvidenceExpired
		if after > head {
			target = replay.ErrCursorAhead
		}
		if _, _, err := d.HistoryPage(ctx, pgOwner, s.ID, after, 10); !errors.Is(err, target) {
			t.Fatal("cursor", after, err)
		}
	}
	other := pgOwner
	other.UserID = "fixture_other"
	if _, _, err = d.HistoryPage(ctx, other, s.ID, 0, 10); !errors.Is(err, workspace.ErrNotFound) {
		t.Fatal("foreign history", err)
	}
	if prior, err := accept(); err != nil || !prior.Replayed || prior.RunID != a.RunID {
		t.Fatal("original acceptance", err)
	}
	var ok bool
	if err = d.pool.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM `+d.schema+`.web_events WHERE session_id=$1)=1 AND
 (SELECT count(*) FROM `+d.schema+`.web_business_results WHERE session_id=$1 AND preparation_v1 IS NOT NULL)=1 AND
 (SELECT count(*) FROM `+d.schema+`.web_runs WHERE session_id=$1 AND prompt IS NULL AND coalesce(octet_length(business_binding),0)=0)=2`, s.ID).Scan(&ok); err != nil || !ok {
		t.Fatal("incorrect retained evidence", err)
	}
	exec(`UPDATE `+d.schema+`.web_business_usage SET run_version=run_version+1 WHERE run_id=$1`, a.RunID)
	if _, err = d.GetRun(ctx, pgOwner, a.RunID); !errors.Is(err, session.ErrCorrupt) {
		t.Fatal("mismatched frozen usage", err)
	}
	exec(`UPDATE `+d.schema+`.web_business_usage SET run_version=run_version-1 WHERE run_id=$1`, a.RunID)
	exec(`UPDATE `+d.schema+`.web_business_budgets SET purge_after=clock_timestamp() WHERE session_id=$1`, s.ID)
	sweep(s.ID)
	if _, err = d.GetRun(ctx, pgOwner, a.RunID); !errors.Is(err, workspace.ErrNotFound) {
		t.Fatal("retired run", err)
	}
	if _, err = create(); !errors.Is(err, workspace.ErrNotFound) {
		t.Fatal("retired creation key reused", err)
	}
	if _, err = d.CreateBusinessSession(ctx, permit, pgOwner, key, s.ConversationID, root, "fixture-model"); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatal("retired key lost fingerprint", err)
	}
	exec(`UPDATE `+d.schema+`.web_business_retired SET expires_at=clock_timestamp() WHERE session_id=$1`, s.ID)
	sweep("")
	if fresh, err := create(); err != nil || fresh.ID == s.ID || fresh.ConversationID == s.ConversationID {
		t.Fatal("expired key did not allocate a fresh round", err)
	}
	if _, err = accept(); !errors.Is(err, workspace.ErrNotFound) {
		t.Fatal("old acceptance revived", err)
	}
}

func TestPostgresBusinessArchiveCapacity(t *testing.T) {
	ctx := t.Context()
	d := postgresFixture(t)
	permit, root := startedFixture(t, d)
	create := func(i int) (SessionDTO, error) {
		return d.CreateBusinessSession(ctx, permit, pgOwner, fmt.Sprintf("archive_session_%03d", i), "", root, "fixture-model")
	}
	var sid string
	for i := range businessSubjectSessions {
		s, err := create(i)
		if err != nil {
			t.Fatal(err)
		}
		sid = s.ID
	}
	if _, err := create(99); !errors.Is(err, ErrQuota) {
		t.Fatal(err)
	}
	if got, err := d.ArchiveBusiness(ctx, permit); got != "" || err != nil {
		t.Fatal("premature sweep", err)
	}
	if err := changed(d.pool.ExecContext(ctx, `UPDATE `+d.schema+`.web_sessions SET created_at=clock_timestamp()-interval '25 hours' WHERE id=$1`, sid)); err != nil {
		t.Fatal(err)
	}
	// Retired keys share cold capacity with retained projections. Exhaust the
	// subject first, then the deployment, without manufacturing hot sessions.
	fill := func(user string, n int) {
		t.Helper()
		_, err := d.pool.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_business_retired(tenant_id,user_id,idempotency_key,fingerprint,session_id,deployment_id,expires_at)
		 SELECT tenant_id,$2,'archive_cold_key_'||i,decode(repeat('00',32),'hex'),'s_cold_'||$2||i,deployment_id,statement_timestamp()+interval '1 day'
		 FROM `+d.schema+`.web_business_budgets CROSS JOIN generate_series(1,$3::int) i WHERE session_id=$1`, sid, user, n)
		if err != nil {
			t.Fatal(err)
		}
	}
	blocked := func() {
		t.Helper()
		if got, err := d.ArchiveBusiness(ctx, permit); err != nil || got != "" {
			t.Fatal("cold capacity exceeded", err)
		}
		if _, err := create(99); !errors.Is(err, ErrQuota) {
			t.Fatal("hot slot released prematurely", err)
		}
	}
	fill(pgOwner.UserID, businessColdSubjectSessions)
	blocked()
	if err := changed(d.pool.ExecContext(ctx, `UPDATE `+d.schema+`.web_business_retired SET expires_at=clock_timestamp() WHERE user_id=$1 AND idempotency_key='archive_cold_key_1'`, pgOwner.UserID)); err != nil {
		t.Fatal(err)
	}
	fill("other", businessColdSessions-businessColdSubjectSessions+1)
	blocked()
	if err := changed(d.pool.ExecContext(ctx, `UPDATE `+d.schema+`.web_business_retired SET expires_at=clock_timestamp() WHERE user_id='other' AND idempotency_key='archive_cold_key_1'`)); err != nil {
		t.Fatal(err)
	}
	if got, err := d.ArchiveBusiness(ctx, permit); got != sid || err != nil {
		t.Fatal("empty sweep", err)
	}
	if prior, err := create(businessSubjectSessions - 1); err != nil || prior.ID != sid {
		t.Fatal("creation replay", err)
	}
	if _, err := d.AcceptBusinessRun(ctx, permit, pgOwner, sid, "archive_run_key_01", "fixture", "", "", "fixture-model", fixtureQueueLimits); !errors.Is(err, ErrBusinessSessionUsed) {
		t.Fatal("reopened empty session", err)
	}
	out := make(chan error, 8)
	for i := range 8 {
		go func() { _, err := create(100 + i); out <- err }()
	}
	wins := 0
	for range 8 {
		if err := <-out; err == nil {
			wins++
		} else if !errors.Is(err, ErrQuota) {
			t.Error(err)
		}
	}
	if wins != 1 {
		t.Fatal("one archived round must release exactly one slot", wins)
	}
}

func TestPostgresBusinessArchiveAdmission(t *testing.T) {
	for _, mode := range []string{"empty", "draft"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			d := postgresFixture(t)
			permit, root := startedFixture(t, d)
			create := func(key, group string) SessionDTO {
				t.Helper()
				s, err := d.CreateBusinessSession(ctx, permit, pgOwner, key, group, root, "fixture-model")
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			s := create("archive_admission_01", "")
			target := s.ID
			var prior string
			accept := func() (AcceptedRun, error) {
				return d.AcceptBusinessRun(ctx, permit, pgOwner, target, "archive_accept_01", "fixture", "", prior, "fixture-model", fixtureQueueLimits)
			}
			if mode == "draft" {
				if _, err := accept(); err != nil {
					t.Fatal(err)
				}
				c, err := d.ClaimNextWithBusiness(ctx, permit, ExecutionLimits{2, 2})
				if err != nil || c == nil {
					t.Fatal("missing claim", err)
				}
				candidate := &BusinessCandidate{Capability: "fixture", CapabilityVersion: 1, Kind: "needs_input", Draft: []byte(`{"partial":true}`), Data: []byte(`{"missing":["city"]}`)}
				if _, err = d.FinalizeBusinessRun(ctx, permit, *c, run.CompletionEvidence{ExecutorStopped: true, CloseConfirmed: true}, appendBusinessEnding(t, d, c), candidate); err != nil {
					t.Fatal(err)
				}
				if err = d.ReleaseBusinessAllocation(ctx, permit, *c); err != nil {
					t.Fatal(err)
				}
				if err = d.pool.QueryRowContext(ctx, `SELECT version FROM `+d.schema+`.web_business_drafts WHERE session_id=$1`, s.ID).Scan(&prior); err != nil {
					t.Fatal(err)
				}
				target = create("archive_admission_02", s.ConversationID).ID
				if err = changed(d.pool.ExecContext(ctx, `UPDATE `+d.schema+`.web_runs SET finished_at=clock_timestamp()-interval '25 hours' WHERE session_id=$1`, s.ID)); err != nil {
					t.Fatal(err)
				}
			} else if err := changed(d.pool.ExecContext(ctx, `UPDATE `+d.schema+`.web_sessions SET created_at=clock_timestamp()-interval '25 hours' WHERE id=$1`, s.ID)); err != nil {
				t.Fatal(err)
			}
			start := make(chan struct{})
			var archived string
			var sweepErr error
			done := make(chan struct{})
			go func() { defer close(done); <-start; archived, sweepErr = d.ArchiveBusiness(ctx, permit) }()
			close(start)
			a, err := accept()
			<-done
			if sweepErr != nil {
				t.Fatal(sweepErr)
			}
			wantArchived, wantRejection := s.ID, ErrBusinessContext
			if mode == "empty" {
				wantRejection = ErrBusinessSessionUsed
				if err == nil {
					wantArchived = ""
				}
			}
			if archived != wantArchived || err != nil && !errors.Is(err, wantRejection) {
				t.Fatal("invalid admission order", err)
			}
			retry, retryErr := accept()
			if err == nil {
				if retryErr != nil || !retry.Replayed || retry.RunID != a.RunID {
					t.Fatal("accepted request lost after sweep", retryErr)
				}
				if mode == "draft" {
					var intact bool
					if err = d.pool.QueryRowContext(ctx, `SELECT business_draft=convert_to('{"partial":true}','UTF8') FROM `+d.schema+`.web_runs WHERE id=$1`, a.RunID).Scan(&intact); err != nil || !intact {
						t.Fatal("accepted draft lost", err)
					}
				}
			} else if !errors.Is(retryErr, wantRejection) {
				t.Fatal("late retry reopened evidence", retryErr)
			}
			var drafts int
			if err = d.pool.QueryRowContext(ctx, `SELECT count(*) FROM `+d.schema+`.web_business_drafts WHERE session_id=$1`, s.ID).Scan(&drafts); err != nil || drafts != 0 {
				t.Fatal("stale draft", err)
			}
		})
	}
}
