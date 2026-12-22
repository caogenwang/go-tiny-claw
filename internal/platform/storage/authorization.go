package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	platformrun "github.com/caogenwang/go-tiny-claw/internal/platform/run"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// AuthorizationSource is private immutable provenance, NEVER a public DTO or
// request field. It does not authorize execution by itself; permit/run probes
// and the current catalog/private workspace checks are still mandatory.
type AuthorizationSource struct {
	Journal      workspace.Journal
	WorkDir      string
	Model        string
	Business     bool
	ArchivedHead int64 // Nonzero only for an archived business round.
}

// SessionAuthorization reads ownership, provenance and immutable session/start
// in one statement snapshot. No mutation, retry, fallback, or long transaction.
func (d *DB) SessionAuthorization(ctx context.Context, p auth.Principal, sid string) (AuthorizationSource, error) {
	if ctx == nil || !p.Valid() || !workspace.ValidSessionID(sid) {
		return AuthorizationSource{}, workspace.ErrNotFound
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	return d.readAuthorization(ctx, d.pool, p, sid, true)
}

// OutputAuthorization establishes ownership, a claimed terminal run and the
// pinned session source in one snapshot. Neither the event range nor usage
// history is needed. End the transaction before touching disk or the network.
func (d *DB) OutputAuthorization(ctx context.Context, p auth.Principal, rid string) (workspace.Journal, error) {
	var none workspace.Journal
	if ctx == nil || !p.Valid() || !workspace.ValidRunID(rid) {
		return none, workspace.ErrNotFound
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	tx, err := d.pool.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return none, err
	}
	defer tx.Rollback()
	snap, err := d.readRunState(ctx, tx, p, rid)
	if err != nil {
		return none, err
	}
	if err := snap.Validate(); err != nil {
		return none, errors.Join(session.ErrCorrupt, err)
	}
	if !platformrun.Terminal(snap.Status) || snap.StartedAt == nil {
		return none, workspace.ErrNotFound
	}
	source, err := d.readAuthorization(ctx, tx, p, snap.SessionID, false)
	if err != nil {
		return none, err
	}
	if err := tx.Commit(); err != nil {
		return none, err
	}
	return source.Journal, nil
}

type rowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (d *DB) readAuthorization(ctx context.Context, q rowQuerier, p auth.Principal, sid string, allowBusiness bool) (AuthorizationSource, error) {
	var source AuthorizationSource
	var raw, start []byte
	var kind, corpusID, version, digest string
	var head int64
	err := q.QueryRowContext(ctx, `SELECT s.kind,s.journal,COALESCE(s.workdir,s.business_workdir),s.model,COALESCE(s.corpus_id,''),COALESCE(s.corpus_version,''),COALESCE(s.corpus_sha256,''),e.data,s.head_seq,COALESCE(b.archived_head,0)
	 FROM `+d.schema+`.web_sessions s LEFT JOIN `+d.schema+`.web_events e ON e.session_id=s.id AND e.seq=1 AND e.event_type='session/start'
	 LEFT JOIN `+d.schema+`.web_business_budgets b ON b.session_id=s.id
	 WHERE s.id=$1 AND s.tenant_id=$2 AND s.user_id=$3`, sid, p.TenantID, p.UserID).Scan(&kind, &raw, &source.WorkDir, &source.Model, &corpusID, &version, &digest, &start, &head, &source.ArchivedHead)
	if errors.Is(err, sql.ErrNoRows) {
		return AuthorizationSource{}, workspace.ErrNotFound
	}
	if err != nil {
		return AuthorizationSource{}, err
	}
	if kind == "business" {
		if !allowBusiness {
			return AuthorizationSource{}, workspace.ErrNotFound
		}
		var initial session.SessionStart
		if raw != nil || !filepath.IsAbs(source.WorkDir) || len(start) > 8192 || json.Unmarshal(start, &initial) != nil || initial.ID != sid || initial.WorkDir != source.WorkDir || initial.Model != source.Model || initial.FormatVersion != session.FormatVersion {
			return AuthorizationSource{}, workspace.ErrReconcile
		}
		if source.ArchivedHead != 0 && source.ArchivedHead != head {
			return AuthorizationSource{}, session.ErrCorrupt
		}
		source.Business = true
		return source, nil
	}
	if kind != "chat" {
		return AuthorizationSource{}, workspace.ErrReconcile
	}
	if err := validateAuthorizationSource(&source, p, sid, raw, start, corpusID, version, digest); err != nil {
		return AuthorizationSource{}, err
	}
	return source, nil
}

func validateAuthorizationSource(s *AuthorizationSource, p auth.Principal, sid string, raw, start []byte, corpusID, version, digest string) error {
	var initial session.SessionStart
	if len(raw) > 8192 || json.Unmarshal(raw, &s.Journal) != nil || json.Unmarshal(start, &initial) != nil {
		return workspace.ErrReconcile
	}
	j := s.Journal
	if j.ID != sid || j.Owner != p || j.Manager == "" || len(j.Token) != 43 || !filepath.IsAbs(s.WorkDir) || s.Model == "" || initial.ID != sid || initial.WorkDir != s.WorkDir || initial.Model != s.Model || initial.FormatVersion != session.FormatVersion || j.CorpusID != corpusID || j.CorpusVersion != version || j.CorpusSHA256 != digest {
		return workspace.ErrReconcile
	}
	if corpusID == "" && (version != "" || digest != "") {
		return workspace.ErrReconcile
	}
	return nil
}
