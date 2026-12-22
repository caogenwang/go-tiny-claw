package storage

import (
	"context"
	"database/sql"
	"errors"
	"math"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	platformrun "github.com/caogenwang/go-tiny-claw/internal/platform/run"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// RunUsage uses the verified interval, or its frozen counts after archival.
// session/end totals are never a substitute for per-message evidence.
func (d *DB) RunUsage(ctx context.Context, p auth.Principal, rid string) (platformrun.RecordedUsage, error) {
	if !p.Valid() || !workspace.ValidRunID(rid) {
		return platformrun.RecordedUsage{}, workspace.ErrNotFound
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	tx, err := d.pool.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return platformrun.RecordedUsage{}, err
	}
	defer tx.Rollback()
	usage, err := d.runUsage(ctx, tx, p, rid)
	if err != nil {
		return platformrun.RecordedUsage{}, err
	}
	if err = tx.Commit(); err != nil {
		return platformrun.RecordedUsage{}, err
	}
	return usage, nil
}

func (d *DB) runUsage(ctx context.Context, tx *sql.Tx, p auth.Principal, rid string) (platformrun.RecordedUsage, error) {
	var u platformrun.RecordedUsage
	var valid, hasEvents bool
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(u.completeness,''),u.prompt_tokens,u.completion_tokens,r.start_seq IS NOT NULL,
		b.archived_head=s.head_seq AND r.status IN ('succeeded','failed','canceled','interrupted')
		AND u.run_id IS NOT NULL AND r.version=u.run_version
		AND (r.before_seq,r.start_seq,r.end_seq) IS NOT DISTINCT FROM (u.before_seq,u.start_seq,u.end_seq)
		AND NOT EXISTS (SELECT 1 FROM `+d.schema+`.web_events e WHERE e.session_id=s.id AND e.seq>1)
		FROM `+d.schema+`.web_runs r JOIN `+d.schema+`.web_sessions s ON s.id=r.session_id
		JOIN `+d.schema+`.web_business_budgets b ON b.session_id=r.business_budget_session
		LEFT JOIN `+d.schema+`.web_business_usage u ON u.run_id=r.id AND u.session_id=s.id
		WHERE r.id=$1 AND s.tenant_id=$2 AND s.user_id=$3 AND b.archived_at IS NOT NULL`, rid, p.TenantID, p.UserID).
		Scan(&u.Completeness, &u.PromptTokens, &u.CompletionTokens, &hasEvents, &valid)
	if errors.Is(err, sql.ErrNoRows) {
		return d.rawRunUsage(ctx, tx, p, rid)
	}
	if err != nil {
		return platformrun.RecordedUsage{}, err
	}
	if !valid || u.Validate(hasEvents) != nil {
		return platformrun.RecordedUsage{}, session.ErrCorrupt
	}
	return u, nil
}

func (d *DB) rawRunUsage(ctx context.Context, tx *sql.Tx, p auth.Principal, rid string) (platformrun.RecordedUsage, error) {
	var sid string
	var head int64
	var before, start, end sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT r.session_id,s.head_seq,r.before_seq,r.start_seq,r.end_seq FROM `+d.schema+`.web_runs r JOIN `+d.schema+`.web_sessions s ON s.id=r.session_id WHERE r.id=$1 AND s.tenant_id=$2 AND s.user_id=$3`, rid, p.TenantID, p.UserID).Scan(&sid, &head, &before, &start, &end)
	if errors.Is(err, sql.ErrNoRows) {
		err = workspace.ErrNotFound
	}
	if err != nil {
		return platformrun.RecordedUsage{}, err
	}
	var accumulator platformrun.UsageAccumulator
	if start.Valid || end.Valid {
		if !before.Valid || !start.Valid || !end.Valid || before.Int64 < 1 || before.Int64 == math.MaxInt64 || start.Int64 != before.Int64+1 || end.Int64 < start.Int64 || end.Int64 > head {
			return platformrun.RecordedUsage{}, session.ErrCorrupt
		}
		for after := before.Int64; after < end.Int64; {
			events, err := d.readEvents(ctx, tx, sid, after, end.Int64, 256)
			if err != nil {
				return platformrun.RecordedUsage{}, err
			}
			// Check attribution, not just an interval that happens to be continuous.
			var count int64
			if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM `+d.schema+`.web_events WHERE session_id=$1 AND seq>$2 AND seq<=$3 AND run_id=$4`, sid, after, events[len(events)-1].Seq, rid).Scan(&count); err != nil {
				return platformrun.RecordedUsage{}, err
			}
			if count != int64(len(events)) {
				return platformrun.RecordedUsage{}, session.ErrCorrupt
			}
			for _, ev := range events {
				if err := accumulator.Add(ev); err != nil {
					return platformrun.RecordedUsage{}, err
				}
			}
			after = events[len(events)-1].Seq
		}
	} else if before.Valid && (before.Int64 < 1 || before.Int64 > head) {
		return platformrun.RecordedUsage{}, session.ErrCorrupt
	}
	return accumulator.Snapshot()
}
