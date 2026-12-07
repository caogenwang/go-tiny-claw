package storage

import (
	"context"
	"database/sql"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
)

// ExecutionStatus is an internal cancellation/ownership probe, not GET Run. It
// checks the live local permit, registered deployment, exact run binding and
// committed interval in one short read snapshot. It does not rescan run usage or
// hold a transaction across model execution. Unknown ownership stops execution.
func (d *DB) ExecutionStatus(ctx context.Context, permit *scheduler.Permit, p auth.Principal, sid string, binding RunBinding) (string, error) {
	if !p.Valid() || !workspace.ValidSessionID(sid) {
		return "", workspace.ErrNotFound
	}
	if !binding.valid() {
		return "", ErrExecution
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	var status string
	err := permit.Use(ctx, func(id scheduler.Identity) error {
		if binding.DeploymentID != id.DeploymentID || binding.InstanceID != id.InstanceID || binding.Generation != id.Generation {
			return ErrExecution
		}
		tx, err := d.pool.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := d.checkInstance(ctx, tx, id); err != nil {
			return err
		}
		store := &EventStore{db: d, owner: p, sid: sid, binding: &binding}
		head, recovery, err := store.sessionHead(ctx, tx, false)
		if err != nil {
			return err
		}
		if recovery {
			return ErrExecution
		}
		if _, err := store.checkRun(ctx, tx, head, false); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT status FROM `+d.schema+`.web_runs WHERE id=$1 AND session_id=$2`, binding.RunID, sid).Scan(&status); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return "", err
	}
	return status, nil
}
