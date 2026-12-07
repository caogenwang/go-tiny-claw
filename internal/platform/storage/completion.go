package storage

import (
	"context"
	"math"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	platformrun "github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// FinalizeRun requires actual executor stop evidence. The production executor
// must collect it, not infer it from HTTP cancellation or a nil harness error.
// Binding, interval, ending records, state/version and recovery flag are checked
// or committed in one transaction. No raw errors or cumulative usage are saved.
func (d *DB) FinalizeRun(ctx context.Context, permit *scheduler.Permit, p auth.Principal, sid string, binding RunBinding, evidence platformrun.CompletionEvidence) (platformrun.Snapshot, error) {
	if !evidence.ExecutorStopped {
		return platformrun.Snapshot{}, platformrun.ErrExecutionStillRunning
	}
	if !p.Valid() || !workspace.ValidSessionID(sid) {
		return platformrun.Snapshot{}, workspace.ErrNotFound
	}
	if !binding.valid() {
		return platformrun.Snapshot{}, ErrExecution
	}
	operation, cancel := d.operation(ctx)
	defer cancel()
	err := permit.Use(operation, func(id scheduler.Identity) error {
		if binding.DeploymentID != id.DeploymentID || binding.InstanceID != id.InstanceID || binding.Generation != id.Generation {
			return ErrExecution
		}
		tx, err := d.pool.BeginTx(operation, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := d.queueGuard(operation, tx); err != nil {
			return err
		}
		if err := d.checkInstance(operation, tx, id); err != nil {
			return err
		}
		s, err := d.lockOwnedSession(operation, tx, p, sid)
		if err != nil {
			return err
		}
		store := &EventStore{db: d, owner: p, sid: sid, binding: &binding}
		version, err := store.checkRun(operation, tx, s.head, true)
		if err != nil {
			return err
		}
		if version == math.MaxInt64 {
			return session.ErrCorrupt
		}
		var before int64
		var current string
		if err := tx.QueryRowContext(operation, `SELECT status,before_seq FROM `+d.schema+`.web_runs WHERE id=$1`, binding.RunID).Scan(&current, &before); err != nil {
			return err
		}
		after := s.head - 2
		if after < before {
			after = before
		}
		tail, err := d.readEvents(operation, tx, sid, after, s.head, 2)
		if err != nil {
			return err
		}
		// This also verifies attribution and checked usage over the full run range.
		if _, err := d.runUsage(operation, tx, p, binding.RunID); err != nil {
			return err
		}
		status, reason, err := platformrun.Completion(current, before, s.head, tail, evidence)
		if err != nil {
			return err
		}
		if !platformrun.CanTransition(current, status) {
			return ErrExecution
		}
		if err := changed(tx.ExecContext(operation, `UPDATE `+d.schema+`.web_runs SET status=$2,reason=$3,finished_at=clock_timestamp(),version=version+1 WHERE id=$1 AND version=$4 AND status=$5`, binding.RunID, status, reason, version, current)); err != nil {
			return err
		}
		if status == platformrun.Interrupted {
			if err := changed(tx.ExecContext(operation, `UPDATE `+d.schema+`.web_sessions SET recovery_required=true WHERE id=$1`, sid)); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
	if err != nil {
		return platformrun.Snapshot{}, err
	}
	return d.GetRun(operation, p, binding.RunID)
}
