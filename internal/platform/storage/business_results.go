package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	platformrun "github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// BusinessResult is only emitted by the owner-authorized Run GET, never the
// shared snapshot DTO used by run lists, cancellation and SSE.
type BusinessResult struct {
	Capability        string          `json:"capability,omitempty"`
	CapabilityVersion uint32          `json:"capability_version,omitempty"`
	SchemaVersion     int             `json:"schema_version"`
	Kind              string          `json:"kind"`
	Data              json.RawMessage `json:"data"`
}

func unavailableBusiness(reason string) *BusinessResult {
	b, _ := json.Marshal(struct {
		Reason string `json:"reason"`
	}{reason})
	return &BusinessResult{SchemaVersion: 1, Kind: "unavailable", Data: b}
}

func businessObject(raw json.RawMessage, limit int) bool {
	if len(raw) < 2 || len(raw) > limit {
		return false
	}
	var obj map[string]json.RawMessage
	return json.Unmarshal(raw, &obj) == nil && obj != nil
}

func validateBusinessCandidate(b *BusinessClaim, c *BusinessCandidate) error {
	if c == nil {
		return nil
	}
	if len(c.Preparation) != 0 && (b.Stage != platformrun.BusinessReadOnly || !businessObject(c.Preparation, 4096)) {
		return ErrExecution
	}
	if !businessNamespace.MatchString(c.Capability) || c.CapabilityVersion == 0 || (b.Capability != "" && (b.Capability != c.Capability || b.CapabilityVersion != c.CapabilityVersion)) {
		return ErrExecution
	}
	switch {
	case b.Stage == platformrun.BusinessRoute && c.Kind == "needs_input" && businessObject(c.Draft, 2048) && businessObject(c.Data, 4096) && len(c.Binding) == 0 && c.ChildPrompt == "":
		var obj map[string]json.RawMessage
		var missing []string
		if json.Unmarshal(c.Data, &obj) == nil && len(obj) == 1 && json.Unmarshal(obj["missing"], &missing) == nil && len(missing) > 0 && len(missing) <= 16 {
			for _, field := range missing {
				if !businessNamespace.MatchString(field) {
					return ErrExecution
				}
			}
			return nil
		}
	case b.Stage == platformrun.BusinessRoute && c.Kind == "routed" && len(c.Draft) == 0 && len(c.Data) == 0 && businessObject(c.Binding, 4096) && len(c.ChildPrompt) <= BusinessPromptBytes && validPrompt(c.ChildPrompt):
		if b.SelectionRequested && !b.Grant.MatchesBinding(c.Binding) {
			return ErrExecution
		}
		return nil
	case b.Stage == platformrun.BusinessReadOnly && b.Capability != "" && businessNamespace.MatchString(c.Kind) && c.Kind != "routed" && c.Kind != "needs_input" && c.Kind != "unavailable" && len(c.Binding) == 0 && len(c.Draft) == 0 && c.ChildPrompt == "" && businessObject(c.Data, 4096):
		return nil
	}
	return ErrExecution
}

// FinalizeBusinessRun confirms real endings and atomically publishes the
// verified result or converts the parent's queue position to a unique child.
func (d *DB) FinalizeBusinessRun(ctx context.Context, permit *scheduler.Permit, c ClaimedRun, evidence platformrun.CompletionEvidence, endSeq int64, candidate *BusinessCandidate) (platformrun.Snapshot, error) {
	if !evidence.ExecutorStopped {
		return platformrun.Snapshot{}, platformrun.ErrExecutionStillRunning
	}
	if c.Business == nil || !c.Owner.Valid() || !workspace.ValidSessionID(c.SessionID) || !c.Binding.valid() || c.BeforeSeq < 1 || !businessToken.MatchString(c.Business.AllocationID) {
		return platformrun.Snapshot{}, ErrExecution
	}
	if err := validateBusinessCandidate(c.Business, candidate); err != nil {
		return platformrun.Snapshot{}, err
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	err := permit.Use(ctx, func(id scheduler.Identity) error {
		tx, err := d.pool.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		locked, err := d.lockCompletion(ctx, tx, id, c.Owner, c.SessionID, c.Binding, evidence)
		if err != nil {
			return err
		}
		if locked.before != c.BeforeSeq || locked.head != endSeq {
			return ErrExecution
		}
		var stage int
		var cap, resource, rv, pv sql.NullString
		var cv, gv sql.NullInt64
		var requested bool
		var deadline time.Time
		var conversation, lease string
		err = tx.QueryRowContext(ctx, `SELECT r.business_stage,r.capability,r.capability_version,r.selection_requested,r.business_resource_key,r.business_grant_version,r.business_resource_version,r.business_policy_version,b.deadline,b.conversation_id,a.id FROM `+d.schema+`.web_runs r JOIN `+d.schema+`.web_business_budgets b ON b.session_id=r.business_budget_session AND b.deployment_id=r.deployment_id AND b.deadline=r.business_deadline JOIN `+d.schema+`.web_business_allocations a ON a.run_id=r.id WHERE r.id=$1 AND r.session_id=$2 AND r.session_kind='business'`, c.Binding.RunID, c.SessionID).Scan(&stage, &cap, &cv, &requested, &resource, &gv, &rv, &pv, &deadline, &conversation, &lease)
		if err != nil {
			return err
		}
		if (stage != 1 && stage != 2) || platformrun.BusinessStage(stage) != c.Business.Stage || cap.String != c.Business.Capability || cv.Int64 != int64(c.Business.CapabilityVersion) || cv.Valid != cap.Valid || !deadline.Equal(c.Business.Budget.Deadline) || requested != c.Business.SelectionRequested || lease != c.Business.AllocationID || !ValidConversationID(conversation) {
			return ErrExecution
		}
		selection := businessSelection{requested: requested}
		if resource.Valid || gv.Valid || rv.Valid || pv.Valid {
			selection.grant = &BusinessGrant{Capability: cap.String, ResourceKey: resource.String, GrantVersion: gv.Int64, ResourceVersion: rv.String, PolicyVersion: pv.String}
		}
		if selection.grant != nil && *selection.grant != c.Business.Grant || selection.grant == nil && c.Business.Grant != (BusinessGrant{}) {
			return ErrExecution
		}
		var ref *businessEvidenceRef
		if candidate != nil {
			ref = &businessEvidenceRef{owner: c.Owner, sessionID: c.SessionID, binding: c.Binding, beforeSeq: c.BeforeSeq, endSeq: endSeq}
			if err = locked.checkBusinessEvidence(*ref); err != nil {
				return err
			}
		}
		// A root deadline never moves. A late successful route keeps its true
		// terminal state, but cannot enqueue a child after that deadline.
		decision, err := d.decideBusinessCompletion(ctx, tx, locked, selection, ref)
		if err != nil {
			return err
		}
		if err = d.persistCompletion(ctx, tx, locked); err != nil {
			return err
		}
		if decision == platformrun.BusinessPublishNothing {
			return tx.Commit()
		}
		result := unavailableBusiness(decision.UnavailableReason())
		if decision == platformrun.BusinessPublishVerified {
			result = &BusinessResult{Capability: candidate.Capability, CapabilityVersion: candidate.CapabilityVersion, SchemaVersion: 1, Kind: candidate.Kind, Data: candidate.Data}
			switch candidate.Kind {
			case "routed":
				var now time.Time
				if err = tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
					return err
				}
				if _, _, err = c.Business.Budget.ForStage(platformrun.BusinessReadOnly, now); errors.Is(err, platformrun.ErrBusinessDeadline) {
					result = unavailableBusiness("precheck_failed")
					break
				} else if err != nil {
					return err
				}
				token, err := auth.RandomToken()
				if err != nil {
					return err
				}
				rid := "r_" + token
				if _, err = tx.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_runs(id,session_id,created_at,status,version,deployment_id,prompt,session_kind,business_stage,business_budget_session,business_deadline,parent_run_id,parent_stage,capability,capability_version,business_binding,selection_requested,business_resource_key,business_grant_version,business_resource_version,business_policy_version) SELECT $1,session_id,greatest($2,created_at+interval '1 microsecond'),'queued',1,deployment_id,$3,'business',2,business_budget_session,business_deadline,id,1,$4,$5,$6,selection_requested,business_resource_key,business_grant_version,business_resource_version,business_policy_version FROM `+d.schema+`.web_runs WHERE id=$7`, rid, now, []byte(candidate.ChildPrompt), candidate.Capability, candidate.CapabilityVersion, []byte(candidate.Binding), c.Binding.RunID); err != nil {
					return err
				}
				result.Data, _ = json.Marshal(map[string]string{"child_run_id": rid})
			case "needs_input":
				token, err := auth.RandomToken()
				if err != nil {
					return err
				}
				version := "ctx_" + token
				if _, err = tx.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_business_drafts(version,tenant_id,user_id,conversation_id,session_id,capability,capability_version,data) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`, version, c.Owner.TenantID, c.Owner.UserID, conversation, c.SessionID, candidate.Capability, candidate.CapabilityVersion, []byte(candidate.Draft)); err != nil {
					return err
				}
				var data map[string]json.RawMessage
				if err = json.Unmarshal(candidate.Data, &data); err != nil {
					return err
				}
				data["context_version"], _ = json.Marshal(version)
				result.Data, err = json.Marshal(data)
				if err != nil {
					return err
				}
			}
		}
		raw, err := json.Marshal(result)
		if err != nil {
			return err
		}
		var preparation []byte
		if decision == platformrun.BusinessPublishVerified && len(candidate.Preparation) > 0 {
			preparation = candidate.Preparation
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_business_results(session_id,run_id,business_stage,result,preparation_v1) VALUES ($1,$2,$3,$4,$5)`, c.SessionID, c.Binding.RunID, stage, raw, preparation); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return platformrun.Snapshot{}, err
	}
	return d.GetRun(ctx, c.Owner, c.Binding.RunID)
}

// GetRunDetail reads snapshot, optional projection and live grant in one MVCC
// snapshot. An old authorized result is never authority for a later response.
func (d *DB) GetRunDetail(ctx context.Context, p auth.Principal, rid string) (platformrun.Snapshot, *BusinessResult, error) {
	snap, result, err := d.getRun(ctx, p, rid, true)
	return snap, result, err
}

func (d *DB) readBusinessResult(ctx context.Context, tx *sql.Tx, p auth.Principal, snap platformrun.Snapshot) (*BusinessResult, error) {
	var raw []byte
	var stage int
	var requested bool
	var cap, resource, rv, pv sql.NullString
	var gv sql.NullInt64
	var child sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT br.result,r.business_stage,r.selection_requested,r.capability,r.business_resource_key,r.business_grant_version,r.business_resource_version,r.business_policy_version,c.id
	 FROM `+d.schema+`.web_business_results br JOIN `+d.schema+`.web_runs r ON r.id=br.run_id
	 LEFT JOIN `+d.schema+`.web_runs c ON c.session_id=r.session_id AND c.parent_run_id=r.id AND c.business_stage=2
	 WHERE br.run_id=$1 AND br.session_id=$2`, snap.ID, snap.SessionID).Scan(&raw, &stage, &requested, &cap, &resource, &gv, &rv, &pv, &child)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var result BusinessResult
	if snap.Status != platformrun.Succeeded || (stage != 1 && stage != 2) || len(raw) > 8192 || json.Unmarshal(raw, &result) != nil || result.SchemaVersion != 1 || !businessObject(result.Data, 8192) {
		return nil, session.ErrCorrupt
	}
	// Check the stored link before a changed grant can mask it as unavailable.
	if (result.Kind == "routed") != child.Valid {
		return nil, session.ErrCorrupt
	}
	if child.Valid {
		var route struct {
			Child string `json:"child_run_id"`
		}
		if json.Unmarshal(result.Data, &route) != nil || route.Child != child.String {
			return nil, session.ErrCorrupt
		}
	}
	if result.Kind == "unavailable" {
		var data struct {
			Reason string `json:"reason"`
		}
		if result.Capability != "" || result.CapabilityVersion != 0 || json.Unmarshal(result.Data, &data) != nil {
			return nil, session.ErrCorrupt
		}
		switch data.Reason {
		case "canceled", "authorization_changed", "precheck_failed":
			return unavailableBusiness(data.Reason), nil
		default:
			return nil, session.ErrCorrupt
		}
	}
	if !businessNamespace.MatchString(result.Capability) || result.CapabilityVersion == 0 || !businessNamespace.MatchString(result.Kind) {
		return nil, session.ErrCorrupt
	}
	if !requested {
		return &result, nil
	}
	if !resource.Valid || !gv.Valid || !rv.Valid || !pv.Valid || !cap.Valid {
		return unavailableBusiness("authorization_changed"), nil
	}
	b := BusinessGrant{Capability: cap.String, ResourceKey: resource.String, GrantVersion: gv.Int64, ResourceVersion: rv.String, PolicyVersion: pv.String}
	if !b.valid() || b.Capability != result.Capability || gv.Int64 == math.MinInt64 {
		return nil, session.ErrCorrupt
	}
	var current businessGrantState
	err = tx.QueryRowContext(ctx, `SELECT allowed,grant_version,resource_version,policy_version FROM `+d.schema+`.web_business_grants WHERE tenant_id=$1 AND user_id=$2 AND capability=$3 AND resource_key=$4`, p.TenantID, p.UserID, b.Capability, b.ResourceKey).Scan(&current.allowed, &current.grantVersion, &current.resourceVersion, &current.policyVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return unavailableBusiness("authorization_changed"), nil
	}
	if err != nil {
		return nil, err
	}
	if b.compare(current) != platformrun.BusinessAuthorizationCurrent {
		return unavailableBusiness("authorization_changed"), nil
	}
	return &result, nil
}
