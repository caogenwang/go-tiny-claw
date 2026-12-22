package storage

import (
	"context"
	"database/sql"
	"errors"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
)

// StartupWorkspaces is a complete bounded DB inventory under the registered
// instance permit. It never releases/reassigns pending creation reservations.
// An unresolved reservation stops startup; no age/timeout is death evidence.
// Returned sources have been checked against immutable seq=1 and owner/source.
func (d *DB) StartupWorkspaces(ctx context.Context, permit *scheduler.Permit, limit int) ([]AuthorizationSource, error) {
	if ctx == nil || permit == nil || limit < 1 || limit > 10000 {
		return nil, workspace.ErrReconcile
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	var sources []AuthorizationSource
	err := permit.Use(ctx, func(id scheduler.Identity) error {
		tx, err := d.pool.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var registered bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+d.schema+`.web_deployments WHERE deployment_id=$1 AND machine_id=$2 AND lock_id=$3 AND instance_id=$4 AND generation=$5)`, id.DeploymentID, id.MachineID, id.LockID, id.InstanceID, id.Generation).Scan(&registered); err != nil {
			return err
		}
		if !registered {
			return scheduler.ErrUnknownExecutor
		}
		var pending bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+d.schema+`.web_session_creations WHERE response IS NULL)`).Scan(&pending); err != nil {
			return err
		}
		if pending {
			return ErrInProgress
		}
		rows, err := tx.QueryContext(ctx, `SELECT s.id,s.tenant_id,s.user_id,s.workdir,s.model,CASE WHEN octet_length(s.journal)<=8192 THEN s.journal END,s.corpus_id,s.corpus_version,s.corpus_sha256,CASE WHEN octet_length(e.data)<=8192 THEN e.data END FROM `+d.schema+`.web_sessions s LEFT JOIN `+d.schema+`.web_events e ON e.session_id=s.id AND e.seq=1 AND e.event_type='session/start' WHERE s.kind='chat' ORDER BY s.id LIMIT $1`, limit+1)
		if err != nil {
			return err
		}
		for rows.Next() {
			var source AuthorizationSource
			var owner auth.Principal
			var sid, corpus, version, digest string
			var raw, start []byte
			if err := rows.Scan(&sid, &owner.TenantID, &owner.UserID, &source.WorkDir, &source.Model, &raw, &corpus, &version, &digest, &start); err != nil {
				return errors.Join(err, rows.Close())
			}
			if len(sources) >= limit {
				return errors.Join(workspace.ErrQuota, rows.Close())
			}
			if !owner.Valid() || !workspace.ValidSessionID(sid) {
				return errors.Join(workspace.ErrReconcile, rows.Close())
			}
			if err := validateAuthorizationSource(&source, owner, sid, raw, start, corpus, version, digest); err != nil {
				return errors.Join(err, rows.Close())
			}
			sources = append(sources, source)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return nil, err // No partial inventory or late/uncertain Commit is usable.
	}
	return sources, nil
}
