//go:build linux || darwin

package storage

import (
	"errors"
	"fmt"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// A missing event without an archive marker must never become zero usage or a
// successful completion. Only mask rows in this test's fresh, private schema.
func TestPostgresBusinessEvidenceGap(t *testing.T) {
	ctx := t.Context()
	d := postgresFixture(t)
	permit, root := startedFixture(t, d)
	create := func(i int) (SessionDTO, error) {
		return d.CreateBusinessSession(ctx, permit, pgOwner, fmt.Sprintf("evidence_session_%03d", i), "", root, "fixture-model")
	}
	s, err := create(0)
	if err != nil {
		t.Fatal(err)
	}
	a, err := d.AcceptBusinessRun(ctx, permit, pgOwner, s.ID, "evidence_run_key_01", "fixture", "", "", "fixture-model", fixtureQueueLimits)
	if err != nil {
		t.Fatal(err)
	}
	c, err := d.ClaimNextWithBusiness(ctx, permit, ExecutionLimits{2, 2})
	if err != nil || c == nil || c.Binding.RunID != a.RunID || c.BeforeSeq != 1 {
		t.Fatal("unexpected claim", err)
	}
	end := appendBusinessEnding(t, d, c)
	finish := func() error {
		_, err := d.FinalizeBusinessRun(ctx, permit, *c, run.CompletionEvidence{ExecutorStopped: true, CloseConfirmed: true}, end, nil)
		return err
	}
	// A view allows every independent read transaction to see the same gap
	// while leaving all evidence (including the two real ending rows) intact.
	if _, err := d.pool.ExecContext(ctx, `ALTER TABLE `+d.schema+`.web_events RENAME TO fixture_events`); err != nil {
		t.Fatal(err)
	}
	mask := func(gap bool) {
		t.Helper()
		query := `CREATE OR REPLACE VIEW ` + d.schema + `.web_events AS SELECT * FROM ` + d.schema + `.fixture_events`
		if gap {
			query += ` WHERE seq <> 2`
		}
		if _, err := d.pool.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	mask(true)
	if err := finish(); !errors.Is(err, session.ErrCorrupt) {
		t.Fatal("accepted incomplete interval", err)
	}
	mask(false)
	if err := finish(); err != nil {
		t.Fatal(err)
	}
	if err := d.ReleaseBusinessAllocation(ctx, permit, *c); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < businessSubjectSessions; i++ {
		if _, err := create(i); err != nil {
			t.Fatal(err)
		}
	}
	if err := changed(d.pool.ExecContext(ctx, `UPDATE `+d.schema+`.web_runs SET finished_at=clock_timestamp()-interval '25 hours' WHERE id=$1`, a.RunID)); err != nil {
		t.Fatal(err)
	}
	for _, gap := range []bool{false, true, false} {
		mask(gap)
		if gap {
			if _, err := d.ArchiveBusiness(ctx, permit); !errors.Is(err, session.ErrCorrupt) {
				t.Fatal("archival accepted a missing event", err)
			}
		}
		check := func(op string, err error) {
			t.Helper()
			if gap && !errors.Is(err, session.ErrCorrupt) || !gap && err != nil {
				t.Fatalf("%s: gap=%t, error=%v", op, gap, err)
			}
		}
		_, err := d.GetRun(ctx, pgOwner, a.RunID)
		check("GetRun", err)
		_, result, err := d.GetRunDetail(ctx, pgOwner, a.RunID)
		check("GetRunDetail", err)
		if gap && result != nil || !gap && (result == nil || result.Kind != "unavailable") {
			t.Fatal("unexpected projection")
		}
		_, _, err = d.ListRuns(ctx, pgOwner, s.ID, nil, 10)
		check("ListRuns", err)
		_, err = d.RunWindow(ctx, pgOwner, s.ID, nil)
		check("RunWindow", err)
		_, _, err = d.HistoryPage(ctx, pgOwner, s.ID, 0, 10)
		check("HistoryPage", err)
		usage, err := d.RunUsage(ctx, pgOwner, a.RunID)
		check("RunUsage", err)
		if !gap && (usage.Completeness != "unknown" || usage.PromptTokens != nil || usage.CompletionTokens != nil) {
			t.Fatal("missing usage must stay unknown")
		}
		if _, err := create(businessSubjectSessions); !errors.Is(err, ErrQuota) {
			t.Fatal("missing evidence changed reservation count", err)
		}
	}
}
