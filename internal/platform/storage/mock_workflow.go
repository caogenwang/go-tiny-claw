package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// MockWorkflow is private to the host. Payload never comes from an HTTP body.
type MockWorkflow struct {
	ID, Intent, Status         string
	Metadata, Payload, Receipt json.RawMessage
	Source                     *BusinessResult
	Grant                      BusinessGrant
}

type MockRequest struct {
	Owner                           auth.Principal
	RunID, Capability, Kind, Action string
	Version                         uint32
	RequiresSelection               bool
}

// The adapter implements pure domain transitions. Only the first transition
// into submission_unknown may supply a new simulated supplier receipt.
type MockTransition func(*MockWorkflow) (changed bool, send json.RawMessage, err error)

func (d *DB) MockWorkflow(ctx context.Context, permit *scheduler.Permit, req MockRequest, step MockTransition) error {
	if !req.Owner.Valid() || !workspace.ValidRunID(req.RunID) {
		return workspace.ErrNotFound
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	var claim MockWorkflow
	var send json.RawMessage
	transact := func(action string) error {
		return permit.Use(ctx, func(id scheduler.Identity) error {
			readOnly := action == "get"
			tx, err := d.pool.BeginTx(ctx, &sql.TxOptions{ReadOnly: readOnly})
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if !readOnly {
				if _, err = d.queueGuard(ctx, tx); err != nil {
					return err
				}
			}
			if err = d.checkInstance(ctx, tx, id); err != nil {
				return err
			}
			p := req.Owner
			if action == "deliver" {
				if err = d.checkMockGrant(ctx, tx, req, claim.Grant, false); err != nil {
					return err
				}
				// This branch is local to the request that committed Begin. Neither
				// replays nor reconciliation can reconstruct a send permit from storage.
				err = changed(tx.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_mock_receipts(intent_id,workflow_id,payload,receipt)
     SELECT intent_id,workflow_id,payload,$1 FROM `+d.schema+`.web_mock_workflows
     WHERE run_id=$2 AND deployment_id=$3 AND tenant_id=$4 AND user_id=$5 AND status='submission_unknown'
     AND intent_id=$6 AND workflow_id=$7 AND payload=$8 AND capability=$9 AND grant_binding IS NOT DISTINCT FROM $10::bytea`,
					[]byte(send), req.RunID, id.DeploymentID, p.TenantID, p.UserID, claim.Intent, claim.ID, []byte(claim.Payload), req.Capability, []byte(claim.Grant.Binding())))
				if err != nil {
					return err
				}
				return tx.Commit()
			}
			var w MockWorkflow
			var binding []byte
			query := `SELECT workflow_id,COALESCE(intent_id,''),status,metadata,payload,grant_binding FROM ` + d.schema + `.web_mock_workflows
     WHERE run_id=$1 AND deployment_id=$2 AND tenant_id=$3 AND user_id=$4 AND capability=$5`
			if !readOnly {
				query += ` FOR UPDATE`
			}
			err = tx.QueryRowContext(ctx, query, req.RunID, id.DeploymentID, p.TenantID, p.UserID, req.Capability).Scan(&w.ID, &w.Intent, &w.Status, &w.Metadata, &w.Payload, &binding)
			fresh := errors.Is(err, sql.ErrNoRows)
			if fresh {
				if action != "prepare" && !readOnly {
					return workspace.ErrNotFound
				}
				if err = d.mockSource(ctx, tx, id.DeploymentID, req, &w); err != nil {
					return err
				}
			} else if err != nil {
				return err
			} else if binding != nil && (json.Unmarshal(binding, &w.Grant) != nil || !w.Grant.MatchesBinding(binding)) {
				return session.ErrCorrupt
			}
			if err = d.checkMockGrant(ctx, tx, req, w.Grant, readOnly); err != nil {
				return err
			}
			if action == "reconcile" && w.Status == "submission_unknown" {
				err = tx.QueryRowContext(ctx, `SELECT receipt FROM `+d.schema+`.web_mock_receipts WHERE intent_id=$1 AND workflow_id=$2 AND payload=$3`, w.Intent, w.ID, []byte(w.Payload)).Scan(&w.Receipt)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}
			prior, grant := w.Status, w.Grant
			update, receipt, err := step(&w)
			if err != nil {
				return err
			}
			if w.Grant != grant {
				return session.ErrCorrupt
			}
			if !update && len(receipt) == 0 {
				return tx.Commit()
			}
			if readOnly || !update || !businessObject(w.Metadata, 8192) {
				return session.ErrCorrupt
			}
			if len(receipt) > 0 {
				if action != "submit" || prior != "confirmed" || w.Status != "submission_unknown" || !businessObject(receipt, 2048) {
					return session.ErrCorrupt
				}
				if req.RequiresSelection {
					// Separate prechecks, re-grants and rule updates cannot send the
					// same material revision twice. Commit this key with Unknown.
					key := businessFingerprint(id.DeploymentID, p.TenantID, p.UserID, grant.Capability, grant.ResourceKey, grant.ResourceVersion)
					var accepted bool
					err = tx.QueryRowContext(ctx, `INSERT INTO `+d.schema+`.web_mock_submission_keys(fingerprint)
                        VALUES ($1) ON CONFLICT DO NOTHING RETURNING true`, key[:]).Scan(&accepted)
					if errors.Is(err, sql.ErrNoRows) {
						return ErrIdempotencyConflict
					}
					if err != nil {
						return err
					}
				}
				claim, send = w, receipt
			}
			if fresh {
				// Drop only resolved or never-sent records long after source retirement.
				if _, err = tx.ExecContext(ctx, `DELETE FROM `+d.schema+`.web_mock_workflows w WHERE deployment_id=$1 AND status<>'submission_unknown'
     AND updated_at < statement_timestamp()-interval '30 days' AND NOT EXISTS (SELECT FROM `+d.schema+`.web_runs r WHERE r.id=w.run_id)`, id.DeploymentID); err != nil {
					return err
				}
				var full bool
				if err = tx.QueryRowContext(ctx, `SELECT count(*) >= $4 OR count(*) FILTER (WHERE tenant_id=$2 AND user_id=$3) >= $5 FROM `+d.schema+`.web_mock_workflows WHERE deployment_id=$1`, id.DeploymentID, p.TenantID, p.UserID, businessColdSessions, businessColdSubjectSessions).Scan(&full); err != nil {
					return err
				}
				if full {
					return ErrQuota
				}
				err = changed(tx.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_mock_workflows(run_id,deployment_id,tenant_id,user_id,capability,workflow_id,payload,metadata,status,grant_binding)
     VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, req.RunID, id.DeploymentID, p.TenantID, p.UserID, req.Capability, w.ID, []byte(w.Payload), []byte(w.Metadata), w.Status, []byte(grant.Binding())))
			} else {
				err = changed(tx.ExecContext(ctx, `UPDATE `+d.schema+`.web_mock_workflows SET metadata=$1,status=$2,intent_id=$3,updated_at=clock_timestamp()
     WHERE workflow_id=$4 AND run_id=$5 AND (intent_id IS NULL OR intent_id=$3)`, []byte(w.Metadata), w.Status, w.Intent, w.ID, req.RunID))
			}
			if err != nil {
				return err
			}
			return tx.Commit()
		})
	}
	switch req.Action {
	case "get", "prepare", "confirm", "submit", "reconcile":
	default:
		return ErrRunInput
	}
	if err := transact(req.Action); err != nil || len(send) == 0 {
		return err
	}
	if err := transact("deliver"); err != nil {
		return err
	}
	return transact("reconcile")
}

// A selected workflow always checks the original grant, even after source GC.
// Writers hold the grant lock until commit; GET takes no locks or write actions.
func (d *DB) checkMockGrant(ctx context.Context, tx *sql.Tx, req MockRequest, g BusinessGrant, readOnly bool) error {
	if !req.RequiresSelection && g == (BusinessGrant{}) {
		return nil
	}
	if !req.RequiresSelection || !g.valid() || g.Capability != req.Capability {
		return workspace.ErrNotFound
	}
	query := `SELECT allowed,grant_version,resource_version,policy_version FROM ` + d.schema + `.web_business_grants
		WHERE tenant_id=$1 AND user_id=$2 AND capability=$3 AND resource_key=$4`
	if !readOnly {
		query += " FOR SHARE"
	}
	var current businessGrantState
	err := tx.QueryRowContext(ctx, query, req.Owner.TenantID, req.Owner.UserID, g.Capability, g.ResourceKey).
		Scan(&current.allowed, &current.grantVersion, &current.resourceVersion, &current.policyVersion)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && g.compare(current) != run.BusinessAuthorizationCurrent) {
		return workspace.ErrNotFound
	}
	return err
}

func (d *DB) mockSource(ctx context.Context, tx *sql.Tx, deployment string, req MockRequest, w *MockWorkflow) error {
	p := req.Owner
	snap, err := d.readRunState(ctx, tx, p, req.RunID)
	if err != nil {
		return err
	}
	if snap.Status != run.Succeeded {
		return workspace.ErrNotFound
	}
	source, err := d.readAuthorization(ctx, tx, p, snap.SessionID, true)
	if err != nil {
		return err
	}
	if !source.Business {
		return workspace.ErrNotFound
	}
	result, err := d.readBusinessResult(ctx, tx, p, snap)
	if err != nil {
		return err
	}
	if result == nil || result.Kind != req.Kind || result.Capability != req.Capability || result.CapabilityVersion != req.Version {
		return workspace.ErrNotFound
	}
	var preparation []byte // legacy results have SQL NULL, not an empty JSON object
	var binding []byte
	var archivedHead, head int64
	g := BusinessGrant{Capability: req.Capability}
	err = tx.QueryRowContext(ctx, `SELECT br.preparation_v1,r.business_binding,COALESCE(b.archived_head,0),s.head_seq,COALESCE(r.business_resource_key,''),
 COALESCE(r.business_grant_version,0),COALESCE(r.business_resource_version,''),COALESCE(r.business_policy_version,'')
 FROM `+d.schema+`.web_business_results br
 JOIN `+d.schema+`.web_runs r ON r.id=br.run_id JOIN `+d.schema+`.web_sessions s ON s.id=r.session_id
 JOIN `+d.schema+`.web_business_budgets b ON b.session_id=s.id
 JOIN `+d.schema+`.web_runs parent ON parent.id=r.parent_run_id AND parent.session_id=s.id
 WHERE r.id=$1 AND r.deployment_id=$2 AND r.capability=$3 AND r.capability_version=$4 AND r.business_stage=2
 AND NOT s.recovery_required AND r.selection_requested=$7 AND parent.selection_requested=$7 AND parent.status='succeeded'
 AND (NOT $7 OR (parent.capability,parent.capability_version,parent.business_resource_key,parent.business_grant_version,
 parent.business_resource_version,parent.business_policy_version)=(r.capability,r.capability_version,r.business_resource_key,
 r.business_grant_version,r.business_resource_version,r.business_policy_version))
 AND r.status='succeeded' AND s.tenant_id=$5 AND s.user_id=$6`, req.RunID, deployment, req.Capability, req.Version, p.TenantID, p.UserID, req.RequiresSelection).
		Scan(&preparation, &binding, &archivedHead, &head, &g.ResourceKey, &g.GrantVersion, &g.ResourceVersion, &g.PolicyVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return workspace.ErrNotFound
	}
	if err != nil {
		return err
	}
	if req.RequiresSelection {
		// Archive erases the execution binding, not the parent/child grant
		// columns or the private preparation snapshot. Read marker and binding
		// in the same statement: a read-only GET can race the archive commit.
		if archivedHead == 0 {
			if !g.MatchesBinding(binding) {
				return session.ErrCorrupt
			}
		} else if archivedHead != head || binding == nil || len(binding) != 0 || !g.valid() {
			return session.ErrCorrupt
		}
		w.Grant = g // MockWorkflow still checks the current grant before use.
	}
	w.Payload = preparation
	w.Source = result
	return nil
}
