package storage

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

type ExecutionLimits struct {
	Global, PerTenant int
}

func (l ExecutionLimits) valid() bool {
	return l.Global > 0 && l.Global <= 10000 && l.PerTenant > 0 && l.PerTenant <= l.Global
}

// ClaimedRun is INTERNAL execution material, never a public DTO. The caller must
// keep the permit alive, apply model budgets, open the bound Store and close all
// resources before submitting a terminal transition. No automatic retry exists.
type ClaimedRun struct {
	SessionID string
	Owner     auth.Principal
	WorkDir   string
	Model     string
	Prompt    string
	Binding   RunBinding
	BeforeSeq int64 // Locked session head persisted in the same claim transaction.
	Business  *BusinessClaim
}

// ClaimNext durably claims at most one task. Tenant service turns persist in the
// same transaction, preventing a busy tenant's backlog from always winning.
// Session FIFO and active-run exclusion also hold under concurrent claim calls.
func (d *DB) ClaimNext(ctx context.Context, permit *scheduler.Permit, limits ExecutionLimits) (*ClaimedRun, error) {
	return d.claimNext(ctx, permit, limits, false)
}

// ClaimNextWithBusiness enables the shared queue's bounded business stages only
// for a runtime that has installed their executor and checked its private root.
func (d *DB) ClaimNextWithBusiness(ctx context.Context, permit *scheduler.Permit, limits ExecutionLimits) (*ClaimedRun, error) {
	return d.claimNext(ctx, permit, limits, true)
}

func (d *DB) claimNext(ctx context.Context, permit *scheduler.Permit, limits ExecutionLimits, business bool) (*ClaimedRun, error) {
	if !limits.valid() {
		return nil, ErrRunInput
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	var claimed *ClaimedRun
	err := permit.Use(ctx, func(id scheduler.Identity) error {
		tx, err := d.pool.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		turn, err := d.queueGuard(ctx, tx)
		if err != nil {
			return err
		}
		if err := d.checkInstance(ctx, tx, id); err != nil {
			return err
		}
		if err := d.expireBusinessQueue(ctx, tx, id.DeploymentID); err != nil {
			return err
		}
		var active int64
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM `+d.schema+`.web_runs WHERE status IN ('running','cancel_requested')`).Scan(&active); err != nil {
			return err
		}
		if active >= int64(limits.Global) {
			return tx.Commit()
		}
		if turn == math.MaxInt64 {
			return session.ErrCorrupt
		}
		c := &ClaimedRun{}
		err = tx.QueryRowContext(ctx, `SELECT r.id,r.session_id,s.tenant_id,s.user_id FROM `+d.schema+`.web_runs r JOIN `+d.schema+`.web_sessions s ON s.id=r.session_id LEFT JOIN `+d.schema+`.web_tenant_turns t ON t.deployment_id=r.deployment_id AND t.tenant_id=s.tenant_id
 WHERE r.deployment_id=$1 AND r.status='queued' AND NOT s.recovery_required
 AND (r.session_kind='chat' OR ($3::boolean AND r.business_deadline>statement_timestamp()
  AND (SELECT count(*) FROM `+d.schema+`.web_business_allocations ba WHERE ba.deployment_id=$1)<$4
  AND (SELECT count(*) FROM `+d.schema+`.web_business_allocations ba JOIN `+d.schema+`.web_sessions bs ON bs.id=ba.session_id WHERE ba.deployment_id=$1 AND bs.tenant_id=s.tenant_id)<$5
  AND NOT EXISTS (SELECT 1 FROM `+d.schema+`.web_business_allocations ba WHERE ba.session_id=r.session_id)))
 AND NOT EXISTS (SELECT 1 FROM `+d.schema+`.web_runs a WHERE a.session_id=r.session_id AND a.status IN ('running','cancel_requested')) AND NOT EXISTS (SELECT 1 FROM `+d.schema+`.web_runs q WHERE q.session_id=r.session_id AND q.status='queued' AND (q.created_at,q.id)<(r.created_at,r.id)) AND (SELECT count(*) FROM `+d.schema+`.web_runs a JOIN `+d.schema+`.web_sessions owner ON owner.id=a.session_id WHERE a.status IN ('running','cancel_requested') AND owner.tenant_id=s.tenant_id)<$2 ORDER BY COALESCE(t.last_served,0),r.created_at,r.id LIMIT 1`, id.DeploymentID, limits.PerTenant, business, businessAllocations, businessTenantAllocations).Scan(&c.Binding.RunID, &c.SessionID, &c.Owner.TenantID, &c.Owner.UserID)
		if errors.Is(err, sql.ErrNoRows) {
			return tx.Commit()
		}
		if err != nil {
			return err
		}
		s, err := d.lockOwnedSession(ctx, tx, c.Owner, c.SessionID)
		if err != nil {
			return err
		}
		if s.recovery {
			return ErrRecoveryRequired
		}
		if s.head < 1 || s.head == math.MaxInt64 {
			return session.ErrCorrupt
		}
		c.BeforeSeq = s.head
		var raw []byte
		var version int64
		var stage int
		var deadline sql.NullTime
		if err := tx.QueryRowContext(ctx, `SELECT prompt,version,business_stage,business_deadline FROM `+d.schema+`.web_runs WHERE id=$1 AND status='queued' FOR UPDATE`, c.Binding.RunID).Scan(&raw, &version, &stage, &deadline); err != nil {
			return err
		}
		if !validPrompt(string(raw)) || version < 1 || version == math.MaxInt64 {
			return session.ErrCorrupt
		}
		c.Prompt, c.WorkDir, c.Model = string(raw), s.workdir, s.model
		c.Binding.DeploymentID, c.Binding.InstanceID, c.Binding.Generation = id.DeploymentID, id.InstanceID, id.Generation
		var now time.Time
		if s.kind == "business" {
			if !deadline.Valid || len(raw) > BusinessPromptBytes || !business {
				return session.ErrCorrupt
			}
			c.Business, now, err = d.readBusinessClaim(ctx, tx, *c, stage, deadline.Time)
			if err != nil {
				return err
			}
			if !now.Before(deadline.Time) {
				if err := d.expireBusinessRun(ctx, tx, c.Binding.RunID, version); err != nil {
					return err
				}
				return tx.Commit()
			}
			c.Business.AllocationID, err = auth.RandomToken()
			if err != nil {
				return err
			}
		} else if s.kind != "chat" || stage != 0 || deadline.Valid {
			return session.ErrCorrupt
		}
		if err := changed(tx.ExecContext(ctx, `UPDATE `+d.schema+`.web_runs SET status='running',instance_id=$2,generation=$3,before_seq=$4,started_at=COALESCE($6,clock_timestamp()),version=version+1 WHERE id=$1 AND status='queued' AND version=$5`, c.Binding.RunID, id.InstanceID, id.Generation, c.BeforeSeq, version, sql.NullTime{Time: now, Valid: !now.IsZero()})); err != nil {
			return err
		}
		if c.Business != nil {
			if _, err := tx.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_business_allocations(id,session_id,run_id,deployment_id,instance_id,generation) VALUES ($1,$2,$3,$4,$5,$6)`, c.Business.AllocationID, c.SessionID, c.Binding.RunID, id.DeploymentID, id.InstanceID, id.Generation); err != nil {
				return err
			}
		}
		if err := changed(tx.ExecContext(ctx, `UPDATE `+d.schema+`.web_queue_guard SET turn=$1 WHERE singleton=true AND turn=$2`, turn+1, turn)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_tenant_turns(deployment_id,tenant_id,last_served) VALUES ($1,$2,$3) ON CONFLICT (deployment_id,tenant_id) DO UPDATE SET last_served=EXCLUDED.last_served`, id.DeploymentID, c.Owner.TenantID, turn+1); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		claimed = c
		return nil
	})
	if err != nil {
		return nil, err
	}
	return claimed, nil
}
