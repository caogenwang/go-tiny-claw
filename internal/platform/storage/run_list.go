package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// RunPosition is trusted, verified keyset state, never authorization. High and
// Before are creation timestamps in PostgreSQL microseconds since the Unix epoch.
type RunPosition struct {
	High   int64  `json:"h"`
	Before int64  `json:"b"`
	ID     string `json:"i"`
}

func (pos RunPosition) Valid() bool {
	return pos.High >= pos.Before && pos.Before > 0 && workspace.ValidRunID(pos.ID)
}

// ListRuns reads membership and complete public snapshots in one transaction per
// page. A recovery-blocked session is readable, including its queued runs.
func (d *DB) ListRuns(ctx context.Context, p auth.Principal, sid string, pos *RunPosition, limit int) ([]run.Snapshot, *RunPosition, error) {
	if !p.Valid() || !workspace.ValidSessionID(sid) {
		return nil, nil, workspace.ErrNotFound
	}
	if limit < 1 || limit > 100 || pos != nil && !pos.Valid() {
		return nil, nil, session.ErrInvalidRange
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	tx, err := d.pool.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	store := EventStore{db: d, owner: p, sid: sid}
	if _, _, err := store.sessionHead(ctx, tx, false); err != nil {
		return nil, nil, err
	}
	query := `SELECT ` + runStateColumns + ` FROM ` + d.schema + `.web_runs r WHERE r.session_id=$1`
	args := []any{sid, limit + 1}
	if pos != nil {
		query += ` AND r.created_at <= $3 AND (r.created_at,r.id) < ($4,$5)`
		args = append(args, time.UnixMicro(pos.High), time.UnixMicro(pos.Before), pos.ID)
	}
	rows, err := tx.QueryContext(ctx, query+` ORDER BY r.created_at DESC,r.id DESC LIMIT $2`, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	items := make([]run.Snapshot, 0, limit)
	more := false
	for rows.Next() {
		if len(items) == limit {
			more = true
			break
		}
		s, err := scanRunState(rows)
		if err != nil {
			return nil, nil, err
		}
		if !workspace.ValidRunID(s.ID) || s.SessionID != sid || s.CreatedAt.UnixMicro() <= 0 {
			return nil, nil, session.ErrCorrupt
		}
		items = append(items, s)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, nil, err
	}
	for i := range items {
		s := &items[i]
		if run.Terminal(s.Status) || s.EventRange.BeforeSeq != nil || s.EventRange.StartSeq != nil || s.EventRange.EndSeq != nil {
			s.RecordedUsage, err = d.runUsage(ctx, tx, p, s.ID)
			if err != nil {
				return nil, nil, err
			}
		}
		if err := s.Validate(); err != nil {
			return nil, nil, errors.Join(session.ErrCorrupt, err)
		}
	}
	var next *RunPosition
	if more {
		high := items[0].CreatedAt.UnixMicro()
		if pos != nil {
			high = pos.High
		}
		last := items[len(items)-1]
		next = &RunPosition{High: high, Before: last.CreatedAt.UnixMicro(), ID: last.ID}
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return items, next, nil
}
