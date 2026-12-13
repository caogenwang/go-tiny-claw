package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
)

var (
	ErrSessionBusy        = errors.New("session has an active run")
	ErrSessionNotEmpty    = errors.New("session is not empty")
	ErrDeletionInProgress = errors.New("session deletion is in progress")
)

// PrepareSessionDeletion atomically verifies ownership and the strict empty
// session predicate, then records a durable cross-filesystem deletion intent.
// A second request resumes an existing intent for the same owner.
func (d *DB) PrepareSessionDeletion(ctx context.Context, p auth.Principal, sid string) (workspace.Journal, error) {
	var j workspace.Journal
	if !p.Valid() || !workspace.ValidSessionID(sid) {
		return j, workspace.ErrNotFound
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	tx, err := d.pool.BeginTx(ctx, nil)
	if err != nil {
		return j, err
	}
	defer tx.Rollback()

	if _, err := d.queueGuard(ctx, tx); err != nil {
		return j, err
	}

	var raw []byte
	var corpusID, version, digest string
	var recovery bool
	var head int64
	err = tx.QueryRowContext(ctx, `SELECT journal,corpus_id,corpus_version,corpus_sha256,recovery_required,head_seq FROM `+d.schema+`.web_sessions WHERE id=$1 AND tenant_id=$2 AND user_id=$3 FOR UPDATE`, sid, p.TenantID, p.UserID).Scan(&raw, &corpusID, &version, &digest, &recovery, &head)
	if errors.Is(err, sql.ErrNoRows) {
		return workspace.Journal{}, workspace.ErrNotFound
	}
	if err != nil {
		return j, err
	}
	var deletionRaw []byte
	err = tx.QueryRowContext(ctx, `SELECT journal FROM `+d.schema+`.web_session_deletions WHERE session_id=$1 AND tenant_id=$2 AND user_id=$3 FOR UPDATE`, sid, p.TenantID, p.UserID).Scan(&deletionRaw)
	if err == nil {
		if json.Unmarshal(deletionRaw, &j) != nil || j.ID != sid || j.Owner != p || j.Ready {
			return workspace.Journal{}, workspace.ErrReconcile
		}
		if err := tx.Commit(); err != nil {
			return workspace.Journal{}, err
		}
		return j, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return j, err
	}
	if json.Unmarshal(raw, &j) != nil || j.ID != sid || j.Owner != p || j.Ready || j.Manager == "" || len(j.Token) != 43 {
		return workspace.Journal{}, workspace.ErrReconcile
	}
	if corpusID != "" || version != "" || digest != "" || recovery || head != 1 {
		return workspace.Journal{}, ErrSessionNotEmpty
	}
	var events, initial, runs, active int64
	if err := tx.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER (WHERE seq=1 AND event_type='session/start') FROM `+d.schema+`.web_events WHERE session_id=$1`, sid).Scan(&events, &initial); err != nil {
		return j, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER (WHERE status IN ('queued','running','cancel_requested')) FROM `+d.schema+`.web_runs WHERE session_id=$1`, sid).Scan(&runs, &active); err != nil {
		return j, err
	}
	if active != 0 {
		return workspace.Journal{}, ErrSessionBusy
	}
	if events != 1 || initial != 1 || runs != 0 {
		return workspace.Journal{}, ErrSessionNotEmpty
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_session_deletions(session_id,tenant_id,user_id,journal,created_at) VALUES ($1,$2,$3,$4,$5)`, sid, p.TenantID, p.UserID, raw, time.Now().UTC()); err != nil {
		return j, err
	}
	if err := tx.Commit(); err != nil {
		return workspace.Journal{}, err
	}
	return j, nil
}

// FinalizeSessionDeletion removes the durable intent and all foreign-key
// dependants after the filesystem manager has confirmed removal.
func (d *DB) FinalizeSessionDeletion(ctx context.Context, p auth.Principal, sid string) error {
	if !p.Valid() || !workspace.ValidSessionID(sid) {
		return workspace.ErrNotFound
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	tx, err := d.pool.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := d.queueGuard(ctx, tx); err != nil {
		return err
	}
	var raw, sessionRaw []byte
	err = tx.QueryRowContext(ctx, `SELECT d.journal,s.journal FROM `+d.schema+`.web_session_deletions d JOIN `+d.schema+`.web_sessions s ON s.id=d.session_id WHERE d.session_id=$1 AND s.tenant_id=$2 AND s.user_id=$3 FOR UPDATE`, sid, p.TenantID, p.UserID).Scan(&raw, &sessionRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return workspace.ErrNotFound
	}
	if err != nil {
		return err
	}
	var deletion, stored workspace.Journal
	if json.Unmarshal(raw, &deletion) != nil || json.Unmarshal(sessionRaw, &stored) != nil || deletion != stored || stored.Ready {
		return workspace.ErrReconcile
	}
	var runs, events, initial int64
	if err := tx.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER (WHERE seq=1 AND event_type='session/start') FROM `+d.schema+`.web_events WHERE session_id=$1`, sid).Scan(&events, &initial); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM `+d.schema+`.web_runs WHERE session_id=$1`, sid).Scan(&runs); err != nil {
		return err
	}
	if runs != 0 || events != 1 || initial != 1 {
		return ErrSessionNotEmpty
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+d.schema+`.web_events WHERE session_id=$1`, sid); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+d.schema+`.web_run_acceptances WHERE session_id=$1 AND tenant_id=$2 AND user_id=$3`, sid, p.TenantID, p.UserID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+d.schema+`.web_session_creations WHERE session_id=$1 AND tenant_id=$2 AND user_id=$3`, sid, p.TenantID, p.UserID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+d.schema+`.web_session_deletions WHERE session_id=$1 AND tenant_id=$2 AND user_id=$3`, sid, p.TenantID, p.UserID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+d.schema+`.web_sessions WHERE id=$1 AND tenant_id=$2 AND user_id=$3`, sid, p.TenantID, p.UserID); err != nil {
		return err
	}
	return tx.Commit()
}

// PendingSessionDeletions is used before normal workspace reconciliation on
// startup. Each record has already passed the owner-bound database check.
func (d *DB) PendingSessionDeletions(ctx context.Context) ([]workspace.Journal, error) {
	ctx, cancel := d.operation(ctx)
	defer cancel()
	rows, err := d.pool.QueryContext(ctx, `SELECT journal FROM `+d.schema+`.web_session_deletions ORDER BY session_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []workspace.Journal
	for rows.Next() {
		var raw []byte
		var j workspace.Journal
		if err := rows.Scan(&raw); err != nil || json.Unmarshal(raw, &j) != nil || !workspace.ValidSessionID(j.ID) || !j.Owner.Valid() || j.Manager == "" || len(j.Token) != 43 {
			return nil, workspace.ErrReconcile
		}
		result = append(result, j)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}
