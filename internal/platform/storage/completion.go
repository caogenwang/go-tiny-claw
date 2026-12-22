package storage

import (
	"context"
	"database/sql"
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
		tx, err := d.pool.BeginTx(operation, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		locked, err := d.lockCompletion(operation, tx, id, p, sid, binding, evidence)
		if err != nil {
			return err
		}
		if locked.kind != "chat" {
			return ErrBusinessKind
		}
		if err := d.persistCompletion(operation, tx, locked); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return platformrun.Snapshot{}, err
	}
	return d.GetRun(operation, p, binding.RunID)
}

func (d *DB) persistCompletion(ctx context.Context, tx *sql.Tx, locked lockedCompletion) error {
	if err := changed(tx.ExecContext(ctx, `UPDATE `+d.schema+`.web_runs SET status=$2,reason=$3,finished_at=clock_timestamp(),version=version+1 WHERE id=$1 AND version=$4 AND status=$5`, locked.binding.RunID, locked.terminal, locked.reason, locked.version, locked.current)); err != nil {
		return err
	}
	if locked.terminal == platformrun.Interrupted {
		return changed(tx.ExecContext(ctx, `UPDATE `+d.schema+`.web_sessions SET recovery_required=true WHERE id=$1`, locked.sessionID))
	}
	return nil
}

type lockedCompletion struct {
	kind                      string
	owner                     auth.Principal
	sessionID                 string
	binding                   RunBinding
	version, before, head     int64
	current, terminal, reason string
}

// lockCompletion is shared by ordinary completion and the future business
// transaction. Its evidence is only valid while this transaction holds the
// queue, owned-session and run locks. Any grant lock must follow those locks.
func (d *DB) lockCompletion(ctx context.Context, tx *sql.Tx, id scheduler.Identity, p auth.Principal, sid string, binding RunBinding, evidence platformrun.CompletionEvidence) (lockedCompletion, error) {
	var locked lockedCompletion
	if binding.DeploymentID != id.DeploymentID || binding.InstanceID != id.InstanceID || binding.Generation != id.Generation {
		return locked, ErrExecution
	}
	if _, err := d.queueGuard(ctx, tx); err != nil {
		return locked, err
	}
	if err := d.checkInstance(ctx, tx, id); err != nil {
		return locked, err
	}
	s, err := d.lockOwnedSession(ctx, tx, p, sid)
	if err != nil {
		return locked, err
	}
	store := EventStore{db: d, owner: p, sid: sid, binding: &binding}
	version, err := store.checkRun(ctx, tx, s.head, true)
	if err != nil {
		return locked, err
	}
	if version == math.MaxInt64 {
		return locked, session.ErrCorrupt
	}
	var before int64
	var current string
	if err := tx.QueryRowContext(ctx, `SELECT status,before_seq FROM `+d.schema+`.web_runs WHERE id=$1`, binding.RunID).Scan(&current, &before); err != nil {
		return locked, err
	}
	tail, err := d.readEvents(ctx, tx, sid, max(before, s.head-2), s.head, 2)
	if err != nil {
		return locked, err
	}
	// This also verifies attribution and checked usage over the full run range.
	if _, err := d.rawRunUsage(ctx, tx, p, binding.RunID); err != nil {
		return locked, err
	}
	status, reason, err := platformrun.Completion(current, before, s.head, tail, evidence)
	if err != nil {
		return locked, err
	}
	if !platformrun.CanTransition(current, status) {
		return locked, ErrExecution
	}
	return lockedCompletion{kind: s.kind, owner: p, sessionID: sid, binding: binding, version: version, before: before, head: s.head, current: current, terminal: status, reason: reason}, nil
}
