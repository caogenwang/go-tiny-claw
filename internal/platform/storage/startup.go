package storage

import (
	"context"
	"database/sql"
	"errors"
	"math"

	platformrun "github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// ConfirmPriorTrace is for startup only, AFTER StartInstance and BEFORE the
// first claim. The runtime owns the same persistent flock throughout pruning.
// A terminal row is immutable, but a terminal status alone is not evidence that
// an allocation belonged to a claimed run in a previous local execution.
func (d *DB) ConfirmPriorTrace(ctx context.Context, permit *scheduler.Permit, a workspace.TraceAllocation) (bool, error) {
	if ctx == nil || !a.Owner.Valid() || !workspace.ValidSessionID(a.SessionID) || !workspace.ValidRunID(a.RunID) {
		return false, workspace.ErrReconcile
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	err := permit.Use(ctx, func(id scheduler.Identity) error {
		tx, err := d.pool.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := d.checkInstance(ctx, tx, id); err != nil {
			return err
		}
		snap, err := d.readRunState(ctx, tx, a.Owner, a.RunID)
		if err != nil {
			return err // A missing or foreign row is never authority to remove files.
		}
		if err := snap.Validate(); err != nil || snap.SessionID != a.SessionID || !platformrun.Terminal(snap.Status) || snap.StartedAt == nil {
			return workspace.ErrReconcile
		}
		var deployment, instance, generation string
		if err := tx.QueryRowContext(ctx, `SELECT deployment_id,instance_id,generation FROM `+d.schema+`.web_runs WHERE id=$1`, a.RunID).Scan(&deployment, &instance, &generation); err != nil {
			return err
		}
		priorToken := func(token, current string) bool {
			return len(token) == 43 && scheduler.ValidIdentifier(token) && token != current
		}
		if deployment != id.DeploymentID || !priorToken(instance, id.InstanceID) || !priorToken(generation, id.Generation) {
			return scheduler.ErrUnknownExecutor
		}
		return tx.Commit()
	})
	return err == nil, err
}

// StartInstance must run before requests/workers. Acquiring the SAME persistent
// local permit proves its previous holder has released it. A different machine,
// state directory/lock identity or unregistered active executor is not takeover
// evidence. No database timeout or disconnected pool is used as death proof.
func (d *DB) StartInstance(ctx context.Context, permit *scheduler.Permit) error {
	ctx, cancel := d.operation(ctx)
	defer cancel()
	return permit.Use(ctx, func(id scheduler.Identity) error {
		tx, err := d.pool.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := d.queueGuard(ctx, tx); err != nil {
			return err
		}
		var others int64
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM `+d.schema+`.web_deployments WHERE deployment_id<>$1`, id.DeploymentID).Scan(&others); err != nil {
			return err
		}
		if others != 0 {
			return scheduler.ErrUnknownExecutor
		} // One deployment/schema.
		var machine, lock, instance, generation string
		err = tx.QueryRowContext(ctx, `SELECT machine_id,lock_id,instance_id,generation FROM `+d.schema+`.web_deployments WHERE deployment_id=$1 FOR UPDATE`, id.DeploymentID).Scan(&machine, &lock, &instance, &generation)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		exists := err == nil
		if exists {
			if machine != id.MachineID || lock != id.LockID {
				return scheduler.ErrUnknownExecutor
			}
		}
		// Do not silently adopt queued records from another/unknown deployment.
		var unknown int64
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM `+d.schema+`.web_runs WHERE status='queued' AND deployment_id IS DISTINCT FROM $1`, id.DeploymentID).Scan(&unknown); err != nil {
			return err
		}
		if unknown != 0 {
			return scheduler.ErrUnknownExecutor
		}
		if exists {
			err = tx.QueryRowContext(ctx, `SELECT count(*) FROM `+d.schema+`.web_runs WHERE status IN ('running','cancel_requested') AND (deployment_id IS DISTINCT FROM $1 OR instance_id IS DISTINCT FROM $2 OR generation IS DISTINCT FROM $3)`, id.DeploymentID, instance, generation).Scan(&unknown)
		} else {
			err = tx.QueryRowContext(ctx, `SELECT count(*) FROM `+d.schema+`.web_runs WHERE status IN ('running','cancel_requested')`).Scan(&unknown)
		}
		if err != nil {
			return err
		}
		if unknown != 0 {
			return scheduler.ErrUnknownExecutor
		}
		// Repeated registration must still reject unknown queue/executor rows,
		// but must not interrupt this instance's own live executions.
		if exists && instance == id.InstanceID && generation == id.Generation {
			return tx.Commit()
		}
		if exists {
			// Lock sessions before runs, exactly as Append does. The queue guard
			// serializes cancel/claim/recovery, but does not replace session locks.
			rows, err := tx.QueryContext(ctx, `SELECT s.id FROM `+d.schema+`.web_sessions s WHERE EXISTS (SELECT 1 FROM `+d.schema+`.web_runs r WHERE r.session_id=s.id AND r.status IN ('running','cancel_requested')) ORDER BY s.id FOR UPDATE`)
			if err != nil {
				return err
			}
			count := 0
			for rows.Next() {
				var sid string
				if err := rows.Scan(&sid); err != nil {
					rows.Close()
					return err
				}
				count++
				if count > 100000 {
					rows.Close()
					return ErrOverload
				}
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return err
			}
			var overflow int64
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM `+d.schema+`.web_runs WHERE status IN ('running','cancel_requested') AND version=$1`, int64(math.MaxInt64)).Scan(&overflow); err != nil {
				return err
			}
			if overflow != 0 {
				return session.ErrCorrupt
			}
			if _, err := tx.ExecContext(ctx, `UPDATE `+d.schema+`.web_sessions s SET recovery_required=true WHERE EXISTS (SELECT 1 FROM `+d.schema+`.web_runs r WHERE r.session_id=s.id AND r.status IN ('running','cancel_requested'))`); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE `+d.schema+`.web_runs SET status='interrupted',reason='executor_lost',finished_at=clock_timestamp(),version=version+1 WHERE status IN ('running','cancel_requested') AND deployment_id=$1 AND instance_id=$2 AND generation=$3`, id.DeploymentID, instance, generation); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_deployments(deployment_id,machine_id,lock_id,instance_id,generation,started_at) VALUES ($1,$2,$3,$4,$5,clock_timestamp()) ON CONFLICT (deployment_id) DO UPDATE SET machine_id=EXCLUDED.machine_id,lock_id=EXCLUDED.lock_id,instance_id=EXCLUDED.instance_id,generation=EXCLUDED.generation,started_at=EXCLUDED.started_at`, id.DeploymentID, id.MachineID, id.LockID, id.InstanceID, id.Generation); err != nil {
			return err
		}
		return tx.Commit()
	})
}
