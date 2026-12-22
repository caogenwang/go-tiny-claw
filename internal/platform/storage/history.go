package storage

import (
	"context"
	"database/sql"
	"errors"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/replay"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// A row limit alone could materialize 500 large model replies. Inspect lengths
// first within the SAME snapshot; a shorter page never skips the next row.
const maxHistorySourceBytes = 32 << 20

// HistoryPage is owner-bound. Callers must separately check current catalog
// access before reading and before sending. No transaction survives the call.
func (d *DB) HistoryPage(ctx context.Context, p auth.Principal, sid string, after int64, limit int) (replay.Page, bool, error) {
	var none replay.Page
	if !p.Valid() || !workspace.ValidSessionID(sid) {
		return none, false, workspace.ErrNotFound
	}
	if after < 0 || limit < 1 || limit > replay.MaxScan {
		return none, false, session.ErrInvalidRange
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	tx, err := d.pool.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return none, false, err
	}
	defer tx.Rollback()
	var head int64
	var kind string
	var archived sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT s.head_seq,s.kind,b.archived_head FROM `+d.schema+`.web_sessions s
		LEFT JOIN `+d.schema+`.web_business_budgets b ON b.session_id=s.id
		WHERE s.id=$1 AND s.tenant_id=$2 AND s.user_id=$3`, sid, p.TenantID, p.UserID).Scan(&head, &kind, &archived)
	if errors.Is(err, sql.ErrNoRows) {
		return none, false, workspace.ErrNotFound
	}
	if err != nil {
		return none, false, err
	}
	if head < 1 || (kind != "chat" && kind != "business") {
		return none, false, session.ErrCorrupt
	}
	if after > head {
		return none, false, replay.ErrCursorAhead
	}
	if archived.Valid {
		if archived.Int64 != head || kind != "business" {
			return none, false, session.ErrCorrupt
		}
		return none, false, replay.ErrEvidenceExpired
	}
	rows, err := d.historyRows(ctx, tx, sid, after, head, limit)
	if err != nil {
		return none, false, err
	}
	for i := range rows {
		r := &rows[i]
		if r.Event.Type != session.TypeSessionEnd {
			continue
		}
		snap, err := d.readRunState(ctx, tx, p, r.RunID)
		if errors.Is(err, workspace.ErrNotFound) {
			return none, false, session.ErrCorrupt
		}
		if err != nil {
			return none, false, err
		}
		if snap.SessionID != sid || snap.Validate() != nil {
			return none, false, session.ErrCorrupt
		}
		if run.Terminal(snap.Status) {
			snap.RecordedUsage, err = d.runUsage(ctx, tx, p, r.RunID)
			if err != nil {
				return none, false, err
			}
		}
		r.Run = &snap
	}
	scan := replay.Scan
	if kind == "business" {
		scan = replay.ScanBusiness
	}
	page, wait, err := scan(sid, after, head, max(1, len(rows)), rows)
	if err != nil {
		return none, false, err
	}
	if err = tx.Commit(); err != nil {
		return none, false, err
	}
	return page, wait, nil
}

func (d *DB) historyRows(ctx context.Context, tx *sql.Tx, sid string, after, head int64, limit int) ([]replay.Row, error) {
	want := min(int64(limit), head-after)
	if want == 0 {
		return nil, nil
	}
	// Metadata and byte lengths only. The query for payloads below covers just
	// this verified prefix; no oversized value is sent to the application.
	meta, err := tx.QueryContext(ctx, `SELECT e.seq,e.run_id,octet_length(e.data),COALESCE(r.business_stage,0) FROM `+d.schema+`.web_events e LEFT JOIN `+d.schema+`.web_runs r ON r.session_id=e.session_id AND r.id=e.run_id WHERE e.session_id=$1 AND e.seq>$2 AND e.seq<=$3 ORDER BY e.seq LIMIT $4`, sid, after, head, want)
	if err != nil {
		return nil, err
	}
	defer meta.Close()
	rows := make([]replay.Row, 0, want)
	used := int64(0)
	short := false
	for meta.Next() {
		var seq, n int64
		var rid sql.NullString
		var stage int
		if err := meta.Scan(&seq, &rid, &n, &stage); err != nil {
			return nil, err
		}
		if seq-after != int64(len(rows))+1 || n < 1 || stage < 0 || stage > 2 {
			return nil, session.ErrCorrupt
		}
		if n > maxHistorySourceBytes-used {
			if len(rows) == 0 {
				return nil, ErrOverload
			}
			short = true
			break
		}
		used += n
		rows = append(rows, replay.Row{RunID: rid.String, BusinessStage: run.BusinessStage(stage)})
	}
	if err := errors.Join(meta.Err(), meta.Close()); err != nil {
		return nil, err
	}
	if !short && int64(len(rows)) != want {
		return nil, session.ErrCorrupt
	}
	events, err := d.readEvents(ctx, tx, sid, after, head, len(rows))
	if err != nil {
		return nil, err
	}
	for i := range events {
		rows[i].Event = events[i]
	}
	return rows, nil
}
