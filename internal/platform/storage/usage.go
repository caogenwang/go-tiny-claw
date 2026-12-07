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

// RunUsage reads ONLY this run's committed interval in one consistent snapshot.
// Pages are bounded; there is no second persisted token counter or session/end
// snapshot substitute. A concurrently appended event is observed on a later call.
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
