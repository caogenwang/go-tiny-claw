package storage

import (
	"context"
	"errors"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

type SessionPosition struct {
	High   int64  `json:"h"`
	Before int64  `json:"b"`
	ID     string `json:"i"`
}

func (p SessionPosition) Valid() bool {
	return p.Before > 0 && p.High >= p.Before && workspace.ValidSessionID(p.ID)
}

// ListSessions reads one statement snapshot. Filter both ownership and pinned
// grants BEFORE order/limit so even the continuation key refers to a visible
// session. No creation-cache bytes, journal, workdir or events are read.
func (d *DB) ListSessions(ctx context.Context, p auth.Principal, grants []workspace.GrantedSnapshot, pos *SessionPosition, limit int) ([]SessionDTO, *SessionPosition, error) {
	if !p.Valid() {
		return nil, nil, workspace.ErrNotFound
	}
	if limit < 1 || limit > 100 || len(grants) > 100 || pos != nil && !pos.Valid() {
		return nil, nil, session.ErrInvalidRange
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	byID := make(map[string]workspace.PublicCorpus, len(grants))
	ids, versions, hashes := make([]string, 0, len(grants)), make([]string, 0, len(grants)), make([]string, 0, len(grants))
	for _, g := range grants {
		ids = append(ids, g.ID)
		versions = append(versions, g.Version)
		hashes = append(hashes, g.SHA256)
		byID[g.ID] = g.PublicCorpus
	}
	query := `SELECT id,created_at,corpus_id,recovery_required,restart_from_run_id FROM ` + d.schema + `.web_sessions s WHERE tenant_id=$1 AND user_id=$2 AND (
 (corpus_id='' AND corpus_version='' AND corpus_sha256='') OR EXISTS (
 SELECT 1 FROM unnest($3::text[], $4::text[], $5::text[]) AS g(id,version,sha) WHERE (s.corpus_id,s.corpus_version,s.corpus_sha256)=(g.id,g.version,g.sha)))`
	args := []any{p.TenantID, p.UserID, ids, versions, hashes, limit + 1}
	if pos != nil {
		query += ` AND created_at <= $7 AND (created_at,id) < ($8,$9)`
		args = append(args, time.UnixMicro(pos.High), time.UnixMicro(pos.Before), pos.ID)
	}
	rows, err := d.pool.QueryContext(ctx, query+` ORDER BY created_at DESC,id DESC LIMIT $6`, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	items := make([]SessionDTO, 0, limit)
	var next *SessionPosition
	for rows.Next() {
		if len(items) == limit {
			last := items[len(items)-1]
			high := items[0].CreatedAt.UnixMicro()
			if pos != nil {
				high = pos.High
			}
			next = &SessionPosition{high, last.CreatedAt.UnixMicro(), last.ID}
			break
		}
		var s SessionDTO
		var cid string
		if err := rows.Scan(&s.ID, &s.CreatedAt, &cid, &s.RecoveryRequired, &s.RestartFromRunID); err != nil {
			return nil, nil, err
		}
		s.CreatedAt = s.CreatedAt.UTC()
		if !workspace.ValidSessionID(s.ID) || s.CreatedAt.UnixMicro() <= 0 || s.RestartFromRunID != nil && !workspace.ValidRunID(*s.RestartFromRunID) {
			return nil, nil, session.ErrCorrupt
		}
		if cid != "" {
			corpus, ok := byID[cid]
			if !ok {
				return nil, nil, session.ErrCorrupt
			}
			s.Corpus = &corpus
		}
		items = append(items, s)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, nil, err
	}
	return items, next, nil
}
