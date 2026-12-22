package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	platformrun "github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

var (
	ErrRecoveryRequired = errors.New("session recovery required")
	ErrQuota            = errors.New("subject task quota exceeded")
	ErrOverload         = errors.New("global task capacity exceeded")
	ErrRunInput         = errors.New("invalid run input or configuration")
)

// QueueLimits bounds ALL nonterminal tasks, not just currently runnable queued
// rows. Blocked recovery queues continue to consume capacity until canceled.
type QueueLimits struct{ Global, PerTenant, PerUser, PerSession int }

// Valid lets trusted configuration fail at startup instead of per request.
func (l QueueLimits) Valid() bool { return l.valid() }

func (l QueueLimits) valid() bool {
	return l.Global > 0 && l.Global <= 100000 && l.PerTenant > 0 && l.PerTenant <= l.Global && l.PerUser > 0 && l.PerUser <= l.PerTenant && l.PerSession > 0 && l.PerSession <= l.PerUser
}

func validPrompt(prompt string) bool {
	return utf8.ValidString(prompt) && utf8.RuneCountInString(prompt) <= 16384 && strings.TrimSpace(prompt) != ""
}

// Prompt bytes are preserved; whitespace/default normalization must not silently
// change the request. Identity/target session belong to the database key scope.
func RunFingerprint(prompt string) [32]byte {
	raw, _ := json.Marshal(struct {
		Prompt string `json:"prompt"`
	}{prompt})
	return sha256.Sum256(raw)
}

type AcceptedRun struct {
	RunID    string
	Response []byte
	Replayed bool
}

func (a AcceptedRun) Location() string { return "/api/v1/runs/" + a.RunID }

func (d *DB) queueGuard(ctx context.Context, tx *sql.Tx) (int64, error) {
	var turn int64
	err := tx.QueryRowContext(ctx, `SELECT turn FROM `+d.schema+`.web_queue_guard WHERE singleton=true FOR UPDATE`).Scan(&turn)
	if err == nil && turn < 0 {
		err = session.ErrCorrupt
	}
	return turn, err
}

func (d *DB) checkInstance(ctx context.Context, tx *sql.Tx, id scheduler.Identity) error {
	var machine, lock, instance, generation string
	err := tx.QueryRowContext(ctx, `SELECT machine_id,lock_id,instance_id,generation FROM `+d.schema+`.web_deployments WHERE deployment_id=$1`, id.DeploymentID).Scan(&machine, &lock, &instance, &generation)
	if errors.Is(err, sql.ErrNoRows) {
		return scheduler.ErrPermitLost
	}
	if err != nil {
		return err
	}
	if machine != id.MachineID || lock != id.LockID || instance != id.InstanceID || generation != id.Generation {
		return scheduler.ErrPermitLost
	}
	return nil
}

type lockedSession struct {
	head               int64
	recovery           bool
	workdir, model     string
	kind, conversation string
}

func (d *DB) lockOwnedSession(ctx context.Context, tx *sql.Tx, p auth.Principal, sid string) (lockedSession, error) {
	var s lockedSession
	err := tx.QueryRowContext(ctx, `SELECT head_seq,recovery_required,COALESCE(workdir,business_workdir),model,kind,COALESCE(conversation_id,'') FROM `+d.schema+`.web_sessions WHERE id=$1 AND tenant_id=$2 AND user_id=$3 FOR UPDATE`, sid, p.TenantID, p.UserID).Scan(&s.head, &s.recovery, &s.workdir, &s.model, &s.kind, &s.conversation)
	if errors.Is(err, sql.ErrNoRows) {
		err = workspace.ErrNotFound
	}
	if err == nil && s.head < 1 {
		err = session.ErrCorrupt
	}
	return s, err
}

func decodeAcceptance(raw []byte, sid, rid string) error {
	var snap platformrun.Snapshot
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&snap) != nil {
		return session.ErrCorrupt
	}
	var extra any
	if dec.Decode(&extra) != io.EOF || snap.Validate() != nil || snap.ID != rid || snap.SessionID != sid || snap.Status != platformrun.Queued || snap.Version != "1" {
		return session.ErrCorrupt
	}
	canonical, err := json.Marshal(snap)
	if err != nil || !bytes.Equal(canonical, raw) {
		return session.ErrCorrupt
	}
	return nil
}

// AcceptRun is a trusted service-layer API. The caller must additionally check
// current corpus authorization before both creation and replay. No public route
// may call it until those checks and the execution lifecycle are wired.
func (d *DB) AcceptRun(ctx context.Context, permit *scheduler.Permit, p auth.Principal, sid, key, prompt string, limits QueueLimits) (AcceptedRun, error) {
	var accepted AcceptedRun
	if !p.Valid() || !workspace.ValidSessionID(sid) {
		return accepted, workspace.ErrNotFound
	}
	if !keyPattern.MatchString(key) || !validPrompt(prompt) || !limits.valid() {
		return accepted, ErrRunInput
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	err := permit.Use(ctx, func(id scheduler.Identity) error {
		tx, err := d.pool.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := d.queueGuard(ctx, tx); err != nil {
			return err
		}
		if err := d.checkInstance(ctx, tx, id); err != nil {
			return err
		}
		s, err := d.lockOwnedSession(ctx, tx, p, sid)
		if err != nil {
			return err
		}
		if s.kind != "chat" {
			return ErrBusinessKind
		}
		var deleting bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+d.schema+`.web_session_deletions WHERE session_id=$1 AND tenant_id=$2 AND user_id=$3)`, sid, p.TenantID, p.UserID).Scan(&deleting); err != nil {
			return err
		}
		if deleting {
			return ErrDeletionInProgress
		}
		fingerprint := RunFingerprint(prompt)
		var stored []byte
		var expired bool
		err = tx.QueryRowContext(ctx, `SELECT fingerprint,run_id,response,accepted_at<=clock_timestamp()-interval '24 hours' FROM `+d.schema+`.web_run_acceptances WHERE tenant_id=$1 AND user_id=$2 AND session_id=$3 AND idempotency_key=$4 FOR UPDATE`, p.TenantID, p.UserID, sid, key).Scan(&stored, &accepted.RunID, &accepted.Response, &expired)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && !expired {
			if !bytes.Equal(stored, fingerprint[:]) {
				return ErrIdempotencyConflict
			}
			if !workspace.ValidRunID(accepted.RunID) {
				return session.ErrCorrupt
			}
			if err := decodeAcceptance(accepted.Response, sid, accepted.RunID); err != nil {
				return err
			}
			accepted.Replayed = true
			return tx.Commit() // Replay is allowed even if recovery is now required.
		}
		if s.recovery {
			return ErrRecoveryRequired
		}
		if err := d.checkQueueCapacity(ctx, tx, p, sid, limits); err != nil {
			return err
		}
		token, err := auth.RandomToken()
		if err != nil {
			return err
		}
		accepted.RunID = "r_" + token
		// We hold the session write lock. Keep subsequent creations strictly above
		// any previously visible list watermark, even if the clock steps back.
		var now time.Time
		if err := tx.QueryRowContext(ctx, `SELECT greatest(clock_timestamp(), (SELECT created_at + interval '1 microsecond' FROM `+d.schema+`.web_runs WHERE session_id=$1 ORDER BY created_at DESC,id DESC LIMIT 1))`, sid).Scan(&now); err != nil {
			return err
		}
		now = now.UTC()
		snap := platformrun.Snapshot{ID: accepted.RunID, SessionID: sid, Version: "1", Status: platformrun.Queued, CreatedAt: now, RecordedUsage: platformrun.RecordedUsage{Completeness: "unknown"}}
		accepted.Response, err = json.Marshal(snap)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_runs(id,session_id,created_at,status,version,deployment_id,prompt) VALUES ($1,$2,$3,'queued',1,$4,$5)`, accepted.RunID, sid, now, id.DeploymentID, []byte(prompt)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_run_acceptances(tenant_id,user_id,session_id,idempotency_key,fingerprint,run_id,response,accepted_at) VALUES ($1,$2,$3,$4,$5,$6,$7,clock_timestamp()) ON CONFLICT (tenant_id,user_id,session_id,idempotency_key) DO UPDATE SET fingerprint=EXCLUDED.fingerprint,run_id=EXCLUDED.run_id,response=EXCLUDED.response,accepted_at=EXCLUDED.accepted_at`, p.TenantID, p.UserID, sid, key, fingerprint[:], accepted.RunID, accepted.Response); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return AcceptedRun{}, err
	} // Commit uncertainty is NOT an ACK.
	return accepted, nil
}

func (d *DB) checkQueueCapacity(ctx context.Context, tx *sql.Tx, p auth.Principal, sid string, limits QueueLimits) error {
	var global, tenant, user, sameSession int
	err := tx.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER (WHERE s.tenant_id=$1),count(*) FILTER (WHERE s.tenant_id=$1 AND s.user_id=$2),count(*) FILTER (WHERE r.session_id=$3) FROM `+d.schema+`.web_runs r JOIN `+d.schema+`.web_sessions s ON s.id=r.session_id WHERE r.status IN ('queued','running','cancel_requested')`, p.TenantID, p.UserID, sid).Scan(&global, &tenant, &user, &sameSession)
	if err != nil {
		return err
	}
	if tenant >= limits.PerTenant || user >= limits.PerUser || sameSession >= limits.PerSession {
		return ErrQuota
	}
	if global >= limits.Global {
		return ErrOverload
	}
	return nil
}

func seqPointer(n sql.NullInt64) *string {
	if !n.Valid {
		return nil
	}
	s := strconv.FormatInt(n.Int64, 10)
	return &s
}

func timePointer(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	u := t.Time.UTC()
	return &u
}

// GetRun derives the version, interval and usage within the SAME MVCC snapshot.
func (d *DB) GetRun(ctx context.Context, p auth.Principal, rid string) (platformrun.Snapshot, error) {
	snap, _, err := d.getRun(ctx, p, rid, false)
	return snap, err
}

func (d *DB) getRun(ctx context.Context, p auth.Principal, rid string, includeResult bool) (platformrun.Snapshot, *BusinessResult, error) {
	var none platformrun.Snapshot
	if !p.Valid() || !workspace.ValidRunID(rid) {
		return none, nil, workspace.ErrNotFound
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	tx, err := d.pool.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return none, nil, err
	}
	defer tx.Rollback()
	snap, err := d.readRunState(ctx, tx, p, rid)
	if err != nil {
		return none, nil, err
	}
	snap.RecordedUsage, err = d.runUsage(ctx, tx, p, rid)
	if err != nil {
		return none, nil, err
	}
	if err := snap.Validate(); err != nil {
		return none, nil, errors.Join(session.ErrCorrupt, err)
	}
	var result *BusinessResult
	if includeResult {
		result, err = d.readBusinessResult(ctx, tx, p, snap)
		if err != nil {
			return none, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return none, nil, err
	}
	return snap, result, nil
}

// readRunState reads only the owned run row, without walking the event history.
func (d *DB) readRunState(ctx context.Context, tx *sql.Tx, p auth.Principal, rid string) (platformrun.Snapshot, error) {
	row := tx.QueryRowContext(ctx, `SELECT `+runStateColumns+` FROM `+d.schema+`.web_runs r JOIN `+d.schema+`.web_sessions s ON s.id=r.session_id WHERE r.id=$1 AND s.tenant_id=$2 AND s.user_id=$3`, rid, p.TenantID, p.UserID)
	return scanRunState(row)
}

const runStateColumns = `r.id,r.session_id,r.version,r.status,r.reason,r.created_at,r.started_at,r.finished_at,r.before_seq,r.start_seq,r.end_seq,r.session_kind,r.business_deadline`

func scanRunState(row interface{ Scan(...any) error }) (platformrun.Snapshot, error) {
	var snap platformrun.Snapshot
	var version int64
	var reason sql.NullString
	var before, start, end sql.NullInt64
	var kind string
	var started, finished, deadline sql.NullTime
	err := row.Scan(&snap.ID, &snap.SessionID, &version, &snap.Status, &reason, &snap.CreatedAt, &started, &finished, &before, &start, &end, &kind, &deadline)
	if errors.Is(err, sql.ErrNoRows) {
		return snap, workspace.ErrNotFound
	}
	if err != nil {
		return snap, err
	}
	// The public Snapshot has no session kind or deadline. Check these here
	// before accepting an unclaimed failure in GetRun, ListRuns or RunWindow.
	if snap.Status == platformrun.Failed && !before.Valid &&
		(kind != "business" || !deadline.Valid || !finished.Valid || finished.Time.Before(deadline.Time)) {
		return platformrun.Snapshot{}, session.ErrCorrupt
	}
	snap.Version = strconv.FormatInt(version, 10)
	if reason.Valid {
		snap.Reason = &reason.String
	}
	snap.CreatedAt = snap.CreatedAt.UTC()
	snap.StartedAt, snap.FinishedAt = timePointer(started), timePointer(finished)
	snap.EventRange = platformrun.EventRange{BeforeSeq: seqPointer(before), StartSeq: seqPointer(start), EndSeq: seqPointer(end)}
	snap.RecordedUsage.Completeness = "unknown" // No event-derived usage in this row.
	return snap, nil
}

// CancelRun persists intent. Only the later executor close/finalization protocol
// can turn a running cancellation into canceled and release execution capacity.
func (d *DB) CancelRun(ctx context.Context, p auth.Principal, rid string) (platformrun.Snapshot, error) {
	if !p.Valid() || !workspace.ValidRunID(rid) {
		return platformrun.Snapshot{}, workspace.ErrNotFound
	}
	operation, cancel := d.operation(ctx)
	defer cancel()
	tx, err := d.pool.BeginTx(operation, nil)
	if err != nil {
		return platformrun.Snapshot{}, err
	}
	defer tx.Rollback()
	if _, err := d.queueGuard(operation, tx); err != nil {
		return platformrun.Snapshot{}, err
	}
	var sid string
	err = tx.QueryRowContext(operation, `SELECT r.session_id FROM `+d.schema+`.web_runs r JOIN `+d.schema+`.web_sessions s ON s.id=r.session_id WHERE r.id=$1 AND s.tenant_id=$2 AND s.user_id=$3`, rid, p.TenantID, p.UserID).Scan(&sid)
	if errors.Is(err, sql.ErrNoRows) {
		err = workspace.ErrNotFound
	}
	if err != nil {
		return platformrun.Snapshot{}, err
	}
	if _, err := d.lockOwnedSession(operation, tx, p, sid); err != nil {
		return platformrun.Snapshot{}, err
	}
	var status string
	var version int64
	if err := tx.QueryRowContext(operation, `SELECT status,version FROM `+d.schema+`.web_runs WHERE id=$1 FOR UPDATE`, rid).Scan(&status, &version); err != nil {
		return platformrun.Snapshot{}, err
	}
	if status == platformrun.Queued || status == platformrun.Running {
		if version < 1 || version == math.MaxInt64 {
			return platformrun.Snapshot{}, session.ErrCorrupt
		}
		if status == platformrun.Queued {
			err = changed(tx.ExecContext(operation, `UPDATE `+d.schema+`.web_runs SET status='canceled',reason='user_canceled',finished_at=clock_timestamp(),version=version+1 WHERE id=$1 AND version=$2 AND status='queued'`, rid, version))
		} else {
			err = changed(tx.ExecContext(operation, `UPDATE `+d.schema+`.web_runs SET status='cancel_requested',version=version+1 WHERE id=$1 AND version=$2 AND status='running'`, rid, version))
		}
		if err != nil {
			return platformrun.Snapshot{}, err
		}
	} else if status != platformrun.CancelRequested && !platformrun.Terminal(status) {
		return platformrun.Snapshot{}, session.ErrCorrupt
	}
	if err := tx.Commit(); err != nil {
		return platformrun.Snapshot{}, err
	}
	return d.GetRun(operation, p, rid)
}
