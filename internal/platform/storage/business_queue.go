package storage

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"path/filepath"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	platformrun "github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// The expiry sweep does not consume a service turn or need an execution slot.
func (d *DB) ExpireBusinessQueue(ctx context.Context, permit *scheduler.Permit) error {
	ctx, cancel := d.operation(ctx)
	defer cancel()
	return permit.Use(ctx, func(id scheduler.Identity) error {
		tx, err := d.pool.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err = d.queueGuard(ctx, tx); err != nil {
			return err
		}
		if err = d.checkInstance(ctx, tx, id); err != nil {
			return err
		}
		if err = d.expireBusinessQueue(ctx, tx, id.DeploymentID); err != nil {
			return err
		}
		return tx.Commit()
	})
}

func (d *DB) expireBusinessQueue(ctx context.Context, tx *sql.Tx, deployment string) error {
	rows, err := tx.QueryContext(ctx, `SELECT r.id,r.session_id,s.tenant_id,s.user_id,r.version FROM `+d.schema+`.web_runs r JOIN `+d.schema+`.web_sessions s ON s.id=r.session_id WHERE r.deployment_id=$1 AND r.session_kind='business' AND r.status='queued' AND r.business_deadline<=statement_timestamp() ORDER BY r.business_deadline,r.id LIMIT 8`, deployment)
	if err != nil {
		return err
	}
	defer rows.Close()
	type item struct {
		rid, sid string
		owner    auth.Principal
		version  int64
	}
	var expired []item
	for rows.Next() {
		var i item
		if err = rows.Scan(&i.rid, &i.sid, &i.owner.TenantID, &i.owner.UserID, &i.version); err != nil {
			return err
		}
		expired = append(expired, i)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, i := range expired {
		if _, err = d.lockOwnedSession(ctx, tx, i.owner, i.sid); err != nil {
			return err
		}
		if err = d.expireBusinessRun(ctx, tx, i.rid, i.version); err != nil {
			return err
		}
	}
	return nil
}

func (d *DB) expireBusinessRun(ctx context.Context, tx *sql.Tx, rid string, version int64) error {
	if version < 1 || version == math.MaxInt64 {
		return session.ErrCorrupt
	}
	return changed(tx.ExecContext(ctx, `UPDATE `+d.schema+`.web_runs SET status='failed',reason='duration_budget',finished_at=clock_timestamp(),version=version+1 WHERE id=$1 AND version=$2 AND status='queued' AND session_kind='business' AND business_deadline<=clock_timestamp()`, rid, version))
}

func (d *DB) readBusinessClaim(ctx context.Context, tx *sql.Tx, c ClaimedRun, stage int, deadline time.Time) (*BusinessClaim, time.Time, error) {
	b := &BusinessClaim{Stage: platformrun.BusinessStage(stage)}
	var cap sql.NullString
	var cv sql.NullInt64
	var now time.Time
	var selection businessSelection
	var resource, resourceVersion, policyVersion sql.NullString
	var grantVersion sql.NullInt64
	var binding, draft []byte
	err := tx.QueryRowContext(ctx, `SELECT b.accepted_at,b.deadline,b.root_tokens,b.route_tokens,b.readonly_tokens,b.root_calls,b.route_calls,b.readonly_calls,r.capability,r.capability_version,r.business_binding,r.business_draft,r.selection_requested,r.business_resource_key,r.business_grant_version,r.business_resource_version,r.business_policy_version,clock_timestamp() FROM `+d.schema+`.web_runs r JOIN `+d.schema+`.web_business_budgets b ON b.session_id=r.business_budget_session AND b.deployment_id=r.deployment_id WHERE r.id=$1 AND r.session_id=$2`, c.Binding.RunID, c.SessionID).Scan(&b.AcceptedAt, &b.Budget.Deadline, &b.Budget.Root.Tokens, &b.Budget.Route.Tokens, &b.Budget.ReadOnly.Tokens, &b.Budget.Root.Calls, &b.Budget.Route.Calls, &b.Budget.ReadOnly.Calls, &cap, &cv, &binding, &draft, &selection.requested, &resource, &grantVersion, &resourceVersion, &policyVersion, &now)
	b.Binding, b.Draft = binding, draft
	if err != nil {
		return nil, time.Time{}, err
	}
	if !deadline.Equal(b.Budget.Deadline) || b.Budget.Deadline.Sub(b.AcceptedAt) != 2*time.Minute || !b.AcceptedAt.Before(b.Budget.Deadline) || cap.Valid != cv.Valid || (cv.Valid && (cv.Int64 <= 0 || cv.Int64 > math.MaxUint32)) || (stage != 1 && stage != 2) {
		return nil, time.Time{}, session.ErrCorrupt
	}
	if _, _, err = b.Budget.ForStage(b.Stage, b.AcceptedAt); err != nil {
		return nil, time.Time{}, err
	}
	b.Capability, b.CapabilityVersion = cap.String, uint32(cv.Int64)
	if resource.Valid || grantVersion.Valid || resourceVersion.Valid || policyVersion.Valid {
		selection.grant = &BusinessGrant{Capability: cap.String, ResourceKey: resource.String, GrantVersion: grantVersion.Int64, ResourceVersion: resourceVersion.String, PolicyVersion: policyVersion.String}
		if !selection.requested || !selection.grant.valid() {
			return nil, time.Time{}, session.ErrCorrupt
		}
		b.Grant = *selection.grant
	}
	b.SelectionRequested = selection.requested
	// Check the stable grant after the queue, session and Run locks. Terminal
	// publication repeats this check; it does not trust this point-in-time result.
	state, err := d.lockBusinessAuthorization(ctx, tx, lockedCompletion{owner: c.Owner}, selection)
	if err != nil {
		return nil, time.Time{}, err
	}
	b.Authorized = state == platformrun.BusinessAuthorizationNotRequired || state == platformrun.BusinessAuthorizationCurrent
	if err = tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return nil, time.Time{}, err
	}
	return b, now, nil
}

// BusinessStartup inventories only the bounded nonterminal set and outstanding
// allocations. An unacknowledged lease is not made safe by age or an empty path.
func (d *DB) BusinessStartup(ctx context.Context, permit *scheduler.Permit, root, model string, enabled bool) error {
	ctx, cancel := d.operation(ctx)
	defer cancel()
	return permit.Use(ctx, func(id scheduler.Identity) error {
		tx, err := d.pool.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err = d.checkInstance(ctx, tx, id); err != nil {
			return err
		}
		var leases int
		if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT id FROM `+d.schema+`.web_business_allocations WHERE deployment_id=$1 LIMIT $2) a`, id.DeploymentID, businessAllocations+1).Scan(&leases); err != nil {
			return err
		}
		if leases != 0 {
			return workspace.ErrReconcile
		}
		rows, err := tx.QueryContext(ctx, `SELECT r.session_id,r.status,s.business_workdir,s.model,s.recovery_required FROM `+d.schema+`.web_runs r JOIN `+d.schema+`.web_sessions s ON s.id=r.session_id WHERE r.deployment_id=$1 AND r.session_kind='business' AND r.status IN ('queued','running','cancel_requested') ORDER BY r.id LIMIT $2`, id.DeploymentID, businessMaxActive+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		count := 0
		for rows.Next() {
			var sid, status, work, storedModel string
			var recovery bool
			if err = rows.Scan(&sid, &status, &work, &storedModel, &recovery); err != nil {
				return err
			}
			count++
			if count > businessMaxActive || status != platformrun.Queued || !workspace.ValidSessionID(sid) || recovery {
				return workspace.ErrReconcile
			}
			if enabled && (storedModel != model || work != filepath.Join(root, sid, "work")) {
				return workspace.ErrReconcile
			}
		}
		if err = errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// ReleaseBusinessAllocation is only for the current confirmed stopped executor,
// after its terminal ACK and successful removal of its identified private files.
func (d *DB) ReleaseBusinessAllocation(ctx context.Context, permit *scheduler.Permit, c ClaimedRun) error {
	if c.Business == nil || !businessToken.MatchString(c.Business.AllocationID) || !c.Owner.Valid() || !workspace.ValidSessionID(c.SessionID) || !c.Binding.valid() {
		return ErrExecution
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	return permit.Use(ctx, func(id scheduler.Identity) error {
		if c.Binding.DeploymentID != id.DeploymentID || c.Binding.InstanceID != id.InstanceID || c.Binding.Generation != id.Generation {
			return ErrExecution
		}
		tx, err := d.pool.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err = d.queueGuard(ctx, tx); err != nil {
			return err
		}
		if err = d.checkInstance(ctx, tx, id); err != nil {
			return err
		}
		if _, err = d.lockOwnedSession(ctx, tx, c.Owner, c.SessionID); err != nil {
			return err
		}
		if err = changed(tx.ExecContext(ctx, `DELETE FROM `+d.schema+`.web_business_allocations a USING `+d.schema+`.web_runs r WHERE a.id=$1 AND a.run_id=$2 AND a.session_id=$3 AND a.deployment_id=$4 AND a.instance_id=$5 AND a.generation=$6 AND r.id=a.run_id AND r.status IN ('succeeded','failed','canceled','interrupted')`, c.Business.AllocationID, c.Binding.RunID, c.SessionID, id.DeploymentID, id.InstanceID, id.Generation)); err != nil {
			return err
		}
		return tx.Commit()
	})
}
