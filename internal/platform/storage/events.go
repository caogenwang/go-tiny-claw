package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// RunBinding is platform-only. It is never serialized into an Event or passed
// to the kernel's Append method. Step 5 supplies it after durable run claiming.
type RunBinding struct {
	RunID        string
	DeploymentID string
	InstanceID   string
	Generation   string
}

func (b RunBinding) valid() bool {
	return workspace.ValidRunID(b.RunID) && b.DeploymentID != "" && b.InstanceID != "" && b.Generation != ""
}

// EventStore is a logical, owner-bound handle borrowing the application's pool.
// The channel gate permits canceled callers to stop waiting, including when a
// different operation on this handle is awaiting a database lock.
type EventStore struct {
	db       *DB
	owner    auth.Principal
	sid      string
	binding  *RunBinding
	gate     chan struct{}
	closed   bool
	writeErr error
}

var _ session.Store = (*EventStore)(nil)

func (d *DB) OpenEventStore(ctx context.Context, p auth.Principal, sid string, binding *RunBinding) (*EventStore, error) {
	if err := d.AuthorizeSession(ctx, p, sid); err != nil {
		return nil, err
	}
	s := &EventStore{db: d, owner: p, sid: sid, gate: make(chan struct{}, 1)}
	s.gate <- struct{}{}
	if binding != nil {
		if !binding.valid() {
			return nil, ErrExecution
		}
		b := *binding
		s.binding = &b
		ctx, cancel := d.operation(ctx)
		defer cancel()
		tx, err := d.pool.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		head, recovery, err := s.sessionHead(ctx, tx, false)
		if err != nil {
			return nil, err
		}
		if recovery {
			return nil, ErrExecution
		}
		if _, err = s.checkRun(ctx, tx, head, false); err != nil {
			return nil, err
		}
		if err = tx.Commit(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *EventStore) enter(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.gate:
		if err := ctx.Err(); err != nil {
			s.leave()
			return err
		}
		if s.closed {
			s.leave()
			return session.ErrClosed
		}
		return nil
	}
}
func (s *EventStore) leave() { s.gate <- struct{}{} }

func (s *EventStore) Close() error {
	<-s.gate
	defer s.leave()
	s.closed = true
	return nil // No pool connection is owned by this logical handle.
}

func (s *EventStore) sessionHead(ctx context.Context, tx *sql.Tx, lock bool) (int64, bool, error) {
	query := `SELECT head_seq,recovery_required FROM ` + s.db.schema + `.web_sessions WHERE id=$1 AND tenant_id=$2 AND user_id=$3`
	if lock {
		query += ` FOR UPDATE`
	}
	var head int64
	var recovery bool
	err := tx.QueryRowContext(ctx, query, s.sid, s.owner.TenantID, s.owner.UserID).Scan(&head, &recovery)
	if errors.Is(err, sql.ErrNoRows) {
		err = workspace.ErrNotFound
	}
	if err == nil && head < 1 {
		err = session.ErrCorrupt
	}
	return head, recovery, err
}

func (s *EventStore) Head(ctx context.Context) (int64, error) {
	ctx, cancel := s.db.operation(ctx)
	defer cancel()
	if err := s.enter(ctx); err != nil {
		return 0, err
	}
	defer s.leave()
	tx, err := s.db.pool.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	head, _, err := s.sessionHead(ctx, tx, false)
	if err != nil {
		return 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return head, nil
}

// readEvents validates a fixed committed prefix within the caller's transaction.
// data is bytea rather than jsonb, preserving kernel JSON bytes (including JSON
// escapes PostgreSQL jsonb rejects) without building a second event envelope.
func (d *DB) readEvents(ctx context.Context, tx *sql.Tx, sid string, after, head int64, limit int) ([]session.Event, error) {
	if after < 0 || after > head || limit < 1 {
		return nil, session.ErrInvalidRange
	}
	want := head - after
	if want > int64(limit) {
		want = int64(limit)
	}
	events := make([]session.Event, 0)
	if want == 0 {
		return events, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT seq,event_type,ts,data FROM `+d.schema+`.web_events WHERE session_id=$1 AND seq>$2 AND seq<=$3 ORDER BY seq LIMIT $4`, sid, after, head, want)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var ev session.Event
		if err := rows.Scan(&ev.Seq, &ev.Type, &ev.TS, &ev.Data); err != nil {
			return nil, err
		}
		if ev.Seq != after+int64(len(events))+1 || !json.Valid(ev.Data) {
			return nil, session.ErrCorrupt
		}
		ev.TS = ev.TS.UTC()
		events = append(events, ev)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	if int64(len(events)) != want {
		return nil, session.ErrCorrupt
	}
	return events, nil
}

func (s *EventStore) ReadAfter(ctx context.Context, after int64, limit int) ([]session.Event, error) {
	ctx, cancel := s.db.operation(ctx)
	defer cancel()
	if err := s.enter(ctx); err != nil {
		return nil, err
	}
	defer s.leave()
	tx, err := s.db.pool.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	head, _, err := s.sessionHead(ctx, tx, false)
	if err != nil {
		return nil, err
	}
	events, err := s.db.readEvents(ctx, tx, s.sid, after, head, limit)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return events, nil
}

// checkRun returns the current version after validating exact executor identity
// and interval continuity. All writers use session -> run lock ordering.
func (s *EventStore) checkRun(ctx context.Context, tx *sql.Tx, head int64, lock bool) (int64, error) {
	b := s.binding
	query := `SELECT status,version,before_seq,start_seq,end_seq,deployment_id,instance_id,generation FROM ` + s.db.schema + `.web_runs WHERE id=$1 AND session_id=$2`
	if lock {
		query += ` FOR UPDATE`
	}
	var status string
	var version int64
	var before, start, end sql.NullInt64
	var deployment, instance, generation sql.NullString
	err := tx.QueryRowContext(ctx, query, b.RunID, s.sid).Scan(&status, &version, &before, &start, &end, &deployment, &instance, &generation)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrExecution
	}
	if err != nil {
		return 0, err
	}
	if (status != "running" && status != "cancel_requested") || !deployment.Valid || !instance.Valid || !generation.Valid || deployment.String != b.DeploymentID || instance.String != b.InstanceID || generation.String != b.Generation || version < 1 || !before.Valid || before.Int64 < 1 {
		return 0, ErrExecution
	}
	if !start.Valid && !end.Valid {
		if before.Int64 != head {
			return 0, session.ErrConflict
		}
	} else if !start.Valid || !end.Valid || before.Int64 == math.MaxInt64 || start.Int64 != before.Int64+1 || end.Int64 < start.Int64 || end.Int64 != head {
		return 0, session.ErrCorrupt
	}
	return version, nil
}

func (s *EventStore) Append(ctx context.Context, expected int64, typ string, data any) (seq int64, err error) {
	ctx, cancel := s.db.operation(ctx)
	defer cancel()
	if err = s.enter(ctx); err != nil {
		return 0, err
	}
	defer s.leave()
	if s.writeErr != nil {
		return 0, s.writeErr
	}
	// Any failed append is fatal for this writer, including ambiguous Commit.
	defer func() {
		if err != nil {
			s.writeErr = err
		}
	}()
	if s.binding == nil {
		return 0, ErrReadOnly
	}
	if expected < 1 {
		return 0, session.ErrInvalidRange
	}
	if expected == math.MaxInt64 || typ == session.TypeSessionStart {
		return 0, session.ErrCorrupt
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return 0, err
	}
	tx, err := s.db.pool.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	head, recovery, err := s.sessionHead(ctx, tx, true)
	if err != nil {
		return 0, err
	}
	if recovery {
		return 0, ErrExecution
	}
	if head != expected {
		return 0, session.ErrConflict
	}
	version, err := s.checkRun(ctx, tx, head, true)
	if err != nil {
		return 0, err
	}
	if version == math.MaxInt64 {
		return 0, session.ErrCorrupt
	}
	seq = head + 1
	if _, err = tx.ExecContext(ctx, `INSERT INTO `+s.db.schema+`.web_events(session_id,seq,event_type,ts,data,run_id) VALUES ($1,$2,$3,$4,$5,$6)`, s.sid, seq, typ, time.Now().UTC().Truncate(time.Microsecond), raw, s.binding.RunID); err != nil {
		return 0, err
	}
	if err = changed(tx.ExecContext(ctx, `UPDATE `+s.db.schema+`.web_sessions SET head_seq=$2 WHERE id=$1 AND head_seq=$3`, s.sid, seq, head)); err != nil {
		return 0, err
	}
	if err = changed(tx.ExecContext(ctx, `UPDATE `+s.db.schema+`.web_runs SET start_seq=COALESCE(start_seq,$2),end_seq=$2,version=version+1 WHERE id=$1 AND version=$3`, s.binding.RunID, seq, version)); err != nil {
		return 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return seq, nil
}
