package storage

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// RunWindow always returns membership, but does not rescan an unchanged run's
// event interval for usage. known belongs to this trusted owner's live reader,
// never to the HTTP client. Ownership, versions and usage use one MVCC snapshot.
func (d *DB) RunWindow(ctx context.Context, p auth.Principal, sid string, known map[string]int64) ([]run.WindowRow, error) {
	if !p.Valid() || !workspace.ValidSessionID(sid) {
		return nil, workspace.ErrNotFound
	}
	if len(known) > run.LiveLimit+run.FinishedLimit {
		return nil, session.ErrInvalidRange
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	tx, err := d.pool.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	store := EventStore{db: d, owner: p, sid: sid}
	if _, _, err := store.sessionHead(ctx, tx, false); err != nil {
		return nil, err
	}
	base := `SELECT ` + runStateColumns + ` FROM ` + d.schema + `.web_runs r WHERE r.session_id=$1 AND `
	// Separate indexed seeks; never let an arbitrarily long queue displace the
	// executing run or the most recently *finished* (not created) tasks.
	read := func(where string, limit int) ([]run.Snapshot, error) {
		rows, err := tx.QueryContext(ctx, base+where+` LIMIT $2`, sid, limit)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var snaps []run.Snapshot
		for rows.Next() {
			s, err := scanRunState(rows)
			if err != nil {
				return nil, err
			}
			snaps = append(snaps, s)
		}
		return snaps, errors.Join(rows.Err(), rows.Close())
	}
	active, err := read(`r.status IN ('running','cancel_requested')`, 1)
	if err != nil {
		return nil, err
	}
	queued, err := read(`r.status='queued' ORDER BY r.created_at,r.id`, run.LiveLimit-len(active))
	if err != nil {
		return nil, err
	}
	finished, err := read(`r.status IN ('succeeded','failed','canceled','interrupted') ORDER BY r.finished_at DESC,r.id DESC`, run.FinishedLimit)
	if err != nil {
		return nil, err
	}
	var result []run.WindowRow
	for _, s := range append(append(active, queued...), finished...) {
		if !workspace.ValidRunID(s.ID) || s.SessionID != sid || s.Validate() != nil {
			return nil, session.ErrCorrupt
		}
		v, _ := strconv.ParseInt(s.Version, 10, 64)
		row := run.WindowRow{ID: s.ID, Version: v}
		switch {
		case known[s.ID] > v:
			return nil, session.ErrCorrupt
		case known[s.ID] != v:
			if s.EventRange.BeforeSeq != nil || run.Terminal(s.Status) {
				s.RecordedUsage, err = d.runUsage(ctx, tx, p, s.ID)
				if err != nil {
					return nil, err
				}
				if s.Validate() != nil {
					return nil, session.ErrCorrupt
				}
			}
			row.Snapshot = &s
		}
		result = append(result, row)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return result, nil
}
