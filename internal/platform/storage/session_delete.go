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

func validateDeletionJournal(raw []byte, p auth.Principal, sid string) (workspace.Journal, error) {
	var j workspace.Journal
	if json.Unmarshal(raw, &j) != nil || j.ID != sid || j.Owner != p || j.Ready || j.Manager == "" || len(j.Token) != 43 {
		return workspace.Journal{}, workspace.ErrReconcile
	}
	return j, nil
}

// validateEmptySession checks the database evidence used both before recording
// an intent and before recovering one. The active-run check deliberately comes
// first so a live task cannot be reported as an ordinary non-empty session.
func (d *DB) validateEmptySession(ctx context.Context, tx *sql.Tx, sid string, corpusID, corpusVersion, corpusSHA256 string, recovery bool, restart sql.NullString, head int64) error {
	var active int64
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM `+d.schema+`.web_runs WHERE session_id=$1 AND status IN ('queued','running','cancel_requested')`, sid).Scan(&active); err != nil {
		return err
	}
	if active != 0 {
		return ErrSessionBusy
	}
	if corpusID != "" || corpusVersion != "" || corpusSHA256 != "" || recovery || restart.Valid || head != 1 {
		return ErrSessionNotEmpty
	}
	var events, initial, runs int64
	if err := tx.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER (WHERE seq=1 AND event_type='session/start') FROM `+d.schema+`.web_events WHERE session_id=$1`, sid).Scan(&events, &initial); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM `+d.schema+`.web_runs WHERE session_id=$1`, sid).Scan(&runs); err != nil {
		return err
	}
	if events != 1 || initial != 1 || runs != 0 {
		return ErrSessionNotEmpty
	}
	return nil
}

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
	var restart sql.NullString
	var head int64
	err = tx.QueryRowContext(ctx, `SELECT journal,corpus_id,corpus_version,corpus_sha256,recovery_required,restart_from_run_id,head_seq FROM `+d.schema+`.web_sessions WHERE id=$1 AND tenant_id=$2 AND user_id=$3 AND kind='chat' FOR UPDATE`, sid, p.TenantID, p.UserID).Scan(&raw, &corpusID, &version, &digest, &recovery, &restart, &head)
	if errors.Is(err, sql.ErrNoRows) {
		return workspace.Journal{}, workspace.ErrNotFound
	}
	if err != nil {
		return j, err
	}
	var errJournal error
	j, errJournal = validateDeletionJournal(raw, p, sid)
	if errJournal != nil {
		return workspace.Journal{}, errJournal
	}
	var deletionTenant, deletionUser, deletionSID string
	var deletionRaw []byte
	err = tx.QueryRowContext(ctx, `SELECT tenant_id,user_id,session_id,journal FROM `+d.schema+`.web_session_deletions WHERE session_id=$1 FOR UPDATE`, sid).Scan(&deletionTenant, &deletionUser, &deletionSID, &deletionRaw)
	if err == nil {
		var deletion workspace.Journal
		if deletionTenant != p.TenantID || deletionUser != p.UserID || deletionSID != sid || json.Unmarshal(deletionRaw, &deletion) != nil || deletion != j {
			return workspace.Journal{}, workspace.ErrReconcile
		}
		return workspace.Journal{}, ErrDeletionInProgress
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return j, err
	}
	if err := d.validateEmptySession(ctx, tx, sid, corpusID, version, digest, recovery, restart, head); err != nil {
		return workspace.Journal{}, err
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
	var deletionTenant, deletionUser, deletionSID string
	var corpusID, corpusVersion, corpusSHA256 string
	var recovery bool
	var head int64
	var restart sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT d.tenant_id,d.user_id,d.session_id,d.journal,s.journal,s.corpus_id,s.corpus_version,s.corpus_sha256,s.recovery_required,s.restart_from_run_id,s.head_seq FROM `+d.schema+`.web_session_deletions d JOIN `+d.schema+`.web_sessions s ON s.id=d.session_id WHERE d.session_id=$1 AND d.tenant_id=$2 AND d.user_id=$3 AND s.tenant_id=$2 AND s.user_id=$3 AND s.kind='chat' FOR UPDATE`, sid, p.TenantID, p.UserID).Scan(&deletionTenant, &deletionUser, &deletionSID, &raw, &sessionRaw, &corpusID, &corpusVersion, &corpusSHA256, &recovery, &restart, &head)
	if errors.Is(err, sql.ErrNoRows) {
		return workspace.ErrNotFound
	}
	if err != nil {
		return err
	}
	deletion, err := validateDeletionJournal(raw, p, sid)
	if err != nil || deletionTenant != p.TenantID || deletionUser != p.UserID || deletionSID != sid {
		return workspace.ErrReconcile
	}
	stored, err := validateDeletionJournal(sessionRaw, p, sid)
	if err != nil || deletion != stored {
		return workspace.ErrReconcile
	}
	if err := d.validateEmptySession(ctx, tx, sid, corpusID, corpusVersion, corpusSHA256, recovery, restart, head); err != nil {
		return err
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
