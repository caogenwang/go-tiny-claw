package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

var keyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)

// SessionDTO is the public create/list shape. Internal workdir, journal,
// executor identity and raw kernel events cannot enter this type.
type SessionDTO struct {
	ID               string                  `json:"id"`
	Mode             string                  `json:"mode,omitempty"`
	ConversationID   string                  `json:"conversation_id,omitempty"`
	CreatedAt        time.Time               `json:"created_at"`
	Corpus           *workspace.PublicCorpus `json:"corpus"`
	RecoveryRequired bool                    `json:"recovery_required"`
	RestartFromRunID *string                 `json:"restart_from_run_id"`
}

// Creation is an opaque reservation, not a lease or permission to steal a
// timed-out creator. The raw accepted response is durable, not re-derived.
type Creation struct {
	Owner       auth.Principal
	Key         string
	Fingerprint [32]byte
	Token       string
	Response    []byte
	SessionID   string
}

// CreationFingerprint accepts validated, expanded inputs. Prompt/run semantics
// remain step 5; this canonical form concerns createSession only.
func CreationFingerprint(corpusID, restartID string) [32]byte {
	raw, _ := json.Marshal(struct {
		Acknowledge bool   `json:"acknowledge_uncertainty"`
		Corpus      string `json:"corpus_id"`
		Restart     string `json:"restart_from_run_id"`
	}{restartID != "", corpusID, restartID})
	return sha256.Sum256(raw)
}

func (d *DB) BeginCreation(ctx context.Context, p auth.Principal, key string, fingerprint [32]byte) (*Creation, error) {
	if !p.Valid() || !keyPattern.MatchString(key) {
		return nil, workspace.ErrNotFound
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	token, err := auth.RandomToken()
	if err != nil {
		return nil, err
	}
	tx, err := d.pool.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_session_creations(tenant_id,user_id,idempotency_key,fingerprint,token) VALUES ($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, p.TenantID, p.UserID, key, fingerprint[:], token)
	if err != nil {
		return nil, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	c := &Creation{Owner: p, Key: key, Fingerprint: fingerprint, Token: token}
	if n == 0 {
		var stored []byte
		var sid sql.NullString
		var expired bool
		if err = tx.QueryRowContext(ctx, `SELECT fingerprint,token,session_id,response,COALESCE(accepted_at <= clock_timestamp()-interval '24 hours',false) FROM `+d.schema+`.web_session_creations WHERE tenant_id=$1 AND user_id=$2 AND idempotency_key=$3 FOR UPDATE`, p.TenantID, p.UserID, key).Scan(&stored, &c.Token, &sid, &c.Response, &expired); err != nil {
			return nil, err
		}
		if expired {
			// A completed key may become new after its minimum retention period.
			// Pending work never expires or allocates another workspace implicitly.
			if err = changed(tx.ExecContext(ctx, `UPDATE `+d.schema+`.web_session_creations SET fingerprint=$4,token=$5,journal=NULL,session_id=NULL,response=NULL,accepted_at=NULL WHERE tenant_id=$1 AND user_id=$2 AND idempotency_key=$3`, p.TenantID, p.UserID, key, fingerprint[:], token)); err != nil {
				return nil, err
			}
			c.Token, c.Response = token, nil
		} else {
			if !bytes.Equal(stored, fingerprint[:]) {
				return nil, ErrIdempotencyConflict
			}
			if !sid.Valid {
				return nil, ErrInProgress
			}
			c.SessionID = sid.String
			var owned string
			if err = tx.QueryRowContext(ctx, `SELECT id FROM `+d.schema+`.web_sessions WHERE id=$1 AND tenant_id=$2 AND user_id=$3`, c.SessionID, p.TenantID, p.UserID).Scan(&owned); errors.Is(err, sql.ErrNoRows) {
				return nil, workspace.ErrNotFound
			} else if err != nil {
				return nil, err
			}
			if !json.Valid(c.Response) {
				return nil, session.ErrCorrupt
			}
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return c, nil
}

func sameJournal(a, b workspace.Journal) bool {
	// Ready is a filesystem confirmation flag, not a database ownership fact.
	a.Ready, b.Ready = false, false
	return a == b
}

func (d *DB) BindCreation(ctx context.Context, c *Creation, j workspace.Journal) error {
	if c == nil || j.Owner != c.Owner || !workspace.ValidSessionID(j.ID) || j.Manager == "" || len(j.Token) != 43 {
		return workspace.ErrReconcile
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	raw, err := json.Marshal(j)
	if err != nil {
		return err
	}
	return changed(d.pool.ExecContext(ctx, `UPDATE `+d.schema+`.web_session_creations SET journal=$6 WHERE tenant_id=$1 AND user_id=$2 AND idempotency_key=$3 AND token=$4 AND fingerprint=$5 AND response IS NULL AND (journal IS NULL OR journal=$6)`, c.Owner.TenantID, c.Owner.UserID, c.Key, c.Token, c.Fingerprint[:], raw))
}

// ReleaseCreation settles a failed or uncertain creation for THIS reservation
// token. FOR UPDATE waits for any still-open CompleteCreation transaction on the
// row, so the observed state is final. A committed response means the earlier
// error was not a rollback: it is returned and nothing is deleted. Otherwise the
// pending row is deleted and can never commit, so the caller may release only
// the workspace it prepared (expected). Any other journal evidence is retained.
// An error (including commit uncertainty) is never deletion proof.
func (d *DB) ReleaseCreation(ctx context.Context, c *Creation, expected *workspace.Journal) ([]byte, error) {
	if ctx == nil || c == nil || c.SessionID != "" || c.Response != nil || len(c.Token) != 43 || !c.Owner.Valid() {
		return nil, workspace.ErrReconcile
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	tx, err := d.pool.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var bound, response []byte
	var sid sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT journal,session_id,response FROM `+d.schema+`.web_session_creations WHERE tenant_id=$1 AND user_id=$2 AND idempotency_key=$3 AND token=$4 AND fingerprint=$5 FOR UPDATE`, c.Owner.TenantID, c.Owner.UserID, c.Key, c.Token, c.Fingerprint[:]).Scan(&bound, &sid, &response)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, workspace.ErrReconcile // Not ours any more; never guess.
	}
	if err != nil {
		return nil, err
	}
	if bound != nil {
		var j workspace.Journal
		if expected == nil || json.Unmarshal(bound, &j) != nil || !sameJournal(j, *expected) {
			return nil, workspace.ErrReconcile
		}
	}
	if response != nil {
		if expected == nil || !sid.Valid || sid.String != expected.ID || !json.Valid(response) {
			return nil, workspace.ErrReconcile
		}
		if err = tx.Commit(); err != nil {
			return nil, err
		}
		return response, nil
	}
	if err = changed(tx.ExecContext(ctx, `DELETE FROM `+d.schema+`.web_session_creations WHERE tenant_id=$1 AND user_id=$2 AND idempotency_key=$3 AND token=$4 AND response IS NULL`, c.Owner.TenantID, c.Owner.UserID, c.Key, c.Token)); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return nil, nil
}

// CompleteCreation commits ownership, provenance, session/start and the exact
// accepted response atomically. Prepare/Confirm are filesystem steps OUTSIDE
// this transaction. An error, especially Commit failure, is not deletion proof.
func (d *DB) CompleteCreation(ctx context.Context, c *Creation, w *workspace.Workspace, model string, corpus *workspace.PublicCorpus, restartID string) ([]byte, error) {
	if c == nil || w == nil || w.Journal.Owner != c.Owner || !workspace.ValidSessionID(w.Journal.ID) || w.WorkDir == "" || model == "" || c.SessionID != "" {
		return nil, workspace.ErrReconcile
	}
	j := w.Journal
	requestCorpus := j.CorpusID
	if restartID != "" {
		requestCorpus = ""
	} // Restart request omits corpus; source is pinned separately.
	if c.Fingerprint != CreationFingerprint(requestCorpus, restartID) {
		return nil, ErrIdempotencyConflict
	}
	if (j.CorpusID == "" && corpus != nil) || (j.CorpusID != "" && (corpus == nil || corpus.ID != j.CorpusID || corpus.Version != j.CorpusVersion)) {
		return nil, workspace.ErrReconcile
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	tx, err := d.pool.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var bound []byte
	if err = tx.QueryRowContext(ctx, `SELECT journal FROM `+d.schema+`.web_session_creations WHERE tenant_id=$1 AND user_id=$2 AND idempotency_key=$3 AND token=$4 AND fingerprint=$5 AND response IS NULL FOR UPDATE`, c.Owner.TenantID, c.Owner.UserID, c.Key, c.Token, c.Fingerprint[:]).Scan(&bound); err != nil {
		return nil, err
	}
	var evidence workspace.Journal
	if json.Unmarshal(bound, &evidence) != nil || !sameJournal(j, evidence) {
		return nil, workspace.ErrReconcile
	}
	var restart *string
	if restartID != "" {
		source, err := d.restartSource(ctx, tx, c.Owner, restartID)
		if err != nil {
			return nil, err
		}
		if source.CorpusID != j.CorpusID || source.CorpusVersion != j.CorpusVersion || source.CorpusSHA256 != j.CorpusSHA256 {
			return nil, workspace.ErrCorpusUnavailable
		}
		restart = &restartID
	}
	// Serialize only the brief DB acceptance for this owner, never the copy.
	// Take the latest timestamp in a *subsequent* READ COMMITTED statement
	// (after any lock wait). Even a backward clock must not splice a later
	// commit into an already-issued session list cursor.
	lock := "go-tiny-claw:session-order:" + d.schema + ":" + c.Owner.TenantID + ":" + c.Owner.UserID
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, lock); err != nil {
		return nil, err
	}
	var now time.Time
	if err := tx.QueryRowContext(ctx, `SELECT greatest(clock_timestamp(), (SELECT created_at + interval '1 microsecond' FROM `+d.schema+`.web_sessions WHERE tenant_id=$1 AND user_id=$2 ORDER BY created_at DESC,id DESC LIMIT 1))`, c.Owner.TenantID, c.Owner.UserID).Scan(&now); err != nil {
		return nil, err
	}
	now = now.UTC()
	response, err := json.Marshal(SessionDTO{ID: j.ID, CreatedAt: now, Corpus: corpus, RestartFromRunID: restart})
	if err != nil {
		return nil, err
	}
	start, err := json.Marshal(session.SessionStart{ID: j.ID, WorkDir: w.WorkDir, Model: model, FormatVersion: session.FormatVersion})
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_sessions(id,tenant_id,user_id,created_at,workdir,model,journal,corpus_id,corpus_version,corpus_sha256,restart_from_run_id,head_seq) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,1)`, j.ID, c.Owner.TenantID, c.Owner.UserID, now, w.WorkDir, model, bound, j.CorpusID, j.CorpusVersion, j.CorpusSHA256, restart); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_events(session_id,seq,event_type,ts,data) VALUES ($1,1,$2,$3,$4)`, j.ID, session.TypeSessionStart, now, start); err != nil {
		return nil, err
	}
	if err = changed(tx.ExecContext(ctx, `UPDATE `+d.schema+`.web_session_creations SET session_id=$6,response=$7,accepted_at=clock_timestamp() WHERE tenant_id=$1 AND user_id=$2 AND idempotency_key=$3 AND token=$4 AND fingerprint=$5 AND response IS NULL`, c.Owner.TenantID, c.Owner.UserID, c.Key, c.Token, c.Fingerprint[:], j.ID, response)); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return response, nil
}

var ErrRestartNotInterrupted = errors.New("restart source is not interrupted")

func (d *DB) restartSource(ctx context.Context, tx *sql.Tx, p auth.Principal, rid string) (workspace.Journal, error) {
	var raw []byte
	var status string
	err := tx.QueryRowContext(ctx, `SELECT s.journal,r.status FROM `+d.schema+`.web_runs r JOIN `+d.schema+`.web_sessions s ON s.id=r.session_id WHERE r.id=$1 AND s.tenant_id=$2 AND s.user_id=$3 AND s.kind='chat'`, rid, p.TenantID, p.UserID).Scan(&raw, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return workspace.Journal{}, workspace.ErrNotFound
	}
	if err != nil {
		return workspace.Journal{}, err
	}
	if status != "interrupted" {
		return workspace.Journal{}, ErrRestartNotInterrupted
	}
	var j workspace.Journal
	if err = json.Unmarshal(raw, &j); err != nil {
		return j, session.ErrCorrupt
	}
	if j.Owner != p {
		return j, workspace.ErrReconcile
	}
	return j, nil
}

func (d *DB) RestartSource(ctx context.Context, p auth.Principal, rid string) (workspace.Journal, error) {
	if !p.Valid() || !workspace.ValidRunID(rid) {
		return workspace.Journal{}, workspace.ErrNotFound
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	tx, err := d.pool.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return workspace.Journal{}, err
	}
	defer tx.Rollback()
	j, err := d.restartSource(ctx, tx, p, rid)
	if err != nil {
		return j, err
	}
	if err = tx.Commit(); err != nil {
		return j, err
	}
	return j, nil
}

// WorkspaceCommitted is a startup-only reconciliation callback. Missing rows
// mean absent ONLY after a successful query. A different journal is not absence
// and must never trigger cleanup of an existing directory.
func (d *DB) WorkspaceCommitted(ctx context.Context, j workspace.Journal) (bool, error) {
	ctx, cancel := d.operation(ctx)
	defer cancel()
	var raw, start []byte
	var workdir, model, tenant, user, kind string
	err := d.pool.QueryRowContext(ctx, `SELECT s.journal,COALESCE(s.workdir,''),s.model,s.tenant_id,s.user_id,s.kind,e.data FROM `+d.schema+`.web_sessions s LEFT JOIN `+d.schema+`.web_events e ON e.session_id=s.id AND e.seq=1 AND e.event_type='session/start' WHERE s.id=$1`, j.ID).Scan(&raw, &workdir, &model, &tenant, &user, &kind, &start)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var stored workspace.Journal
	var initial session.SessionStart
	if kind != "chat" || json.Unmarshal(raw, &stored) != nil || !sameJournal(stored, j) || tenant != j.Owner.TenantID || user != j.Owner.UserID || json.Unmarshal(start, &initial) != nil || initial.ID != j.ID || initial.WorkDir != workdir || initial.Model != model || initial.FormatVersion != session.FormatVersion {
		return false, workspace.ErrReconcile
	}
	// Expired idempotency keys may have been reused. The committed session and
	// immutable initial event remain authoritative after the 24h replay window.
	return true, nil
}
