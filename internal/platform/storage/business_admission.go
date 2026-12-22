package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"regexp"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	platformrun "github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

const (
	BusinessMode              = "business_auto"
	businessSessions          = 64
	businessSubjectSessions   = 48
	businessAllocations       = 8
	businessTenantAllocations = 2
	businessMaxActive         = 2 * businessSessions
	BusinessPromptBytes       = 2048
)

var (
	ErrBusinessContext     = errors.New("business context is no longer available")
	ErrBusinessSessionUsed = errors.New("business session already accepted a request")
	ErrBusinessKind        = errors.New("session mode mismatch")
	businessToken          = regexp.MustCompile(`^[a-zA-Z0-9_-]{43}$`)
)

func ValidConversationID(id string) bool {
	return len(id) == 48 && id[:5] == "conv_" && businessToken.MatchString(id[5:])
}
func ValidContextVersion(id string) bool {
	return len(id) == 47 && id[:4] == "ctx_" && businessToken.MatchString(id[4:])
}

// BusinessClaim carries host material only. None of these fields are in Snapshot.
type BusinessClaim struct {
	Stage                          platformrun.BusinessStage
	Budget                         platformrun.BusinessBudget
	AcceptedAt                     time.Time
	Capability                     string
	CapabilityVersion              uint32
	Binding, Draft                 json.RawMessage
	SelectionRequested, Authorized bool
	Grant                          BusinessGrant
	AllocationID                   string
}

// BusinessCandidate is produced only by trusted, versioned evidence validators.
// Storage generates references and enforces the admissible stage/shape.
type BusinessCandidate struct {
	Capability           string
	CapabilityVersion    uint32
	Kind                 string
	Data, Draft, Binding json.RawMessage
	ChildPrompt          string
	Preparation          json.RawMessage `json:"-"` // Private verified input, never part of the public projection.
}

func businessFingerprint(fields ...string) [32]byte {
	raw, _ := json.Marshal(fields)
	return sha256.Sum256(raw)
}

// CreateBusinessSession reserves a whole bounded lifetime upfront. The queue
// guard serializes reservations across subjects, in addition to queue changes.
// The stored path names an as-yet nonexistent, host-only transient directory.
func (d *DB) CreateBusinessSession(ctx context.Context, permit *scheduler.Permit, p auth.Principal, key, conversation, root, model string) (SessionDTO, error) {
	if !p.Valid() || !keyPattern.MatchString(key) || (conversation != "" && !ValidConversationID(conversation)) || !filepath.IsAbs(root) || filepath.Clean(root) != root || len(root) > 1024 || model == "" || len(model) > 256 {
		return SessionDTO{}, ErrRunInput
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	var result SessionDTO
	err := permit.Use(ctx, func(id scheduler.Identity) error {
		tx, err := d.pool.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := d.queueGuard(ctx, tx); err != nil {
			return err
		}
		if err := d.checkInstance(ctx, tx, id); err != nil {
			return err
		}
		fingerprint := businessFingerprint(BusinessMode, conversation)
		var prior []byte
		err = tx.QueryRowContext(ctx, `SELECT c.fingerprint,s.id,s.conversation_id,s.created_at FROM `+d.schema+`.web_business_creations c JOIN `+d.schema+`.web_sessions s ON s.id=c.session_id WHERE c.tenant_id=$1 AND c.user_id=$2 AND c.idempotency_key=$3`, p.TenantID, p.UserID, key).Scan(&prior, &result.ID, &result.ConversationID, &result.CreatedAt)
		if err == nil {
			if !bytes.Equal(prior, fingerprint[:]) {
				return ErrIdempotencyConflict
			}
			if !workspace.ValidSessionID(result.ID) || !ValidConversationID(result.ConversationID) {
				return session.ErrCorrupt
			}
			result.Mode, result.CreatedAt = BusinessMode, result.CreatedAt.UTC()
			return tx.Commit()
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		err = tx.QueryRowContext(ctx, `SELECT fingerprint FROM `+d.schema+`.web_business_retired WHERE tenant_id=$1 AND user_id=$2 AND idempotency_key=$3`, p.TenantID, p.UserID, key).Scan(&prior)
		if err == nil {
			if !bytes.Equal(prior, fingerprint[:]) {
				return ErrIdempotencyConflict
			}
			return workspace.ErrNotFound
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if conversation != "" {
			if err := d.authorizeBusinessConversation(ctx, tx, p, conversation); err != nil {
				return err
			}
		}
		var global, subject int
		err = tx.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER (WHERE tenant_id=$2 AND user_id=$3) FROM (SELECT tenant_id,user_id FROM `+d.schema+`.web_business_budgets WHERE deployment_id=$1 AND archived_at IS NULL LIMIT $4) b`, id.DeploymentID, p.TenantID, p.UserID, businessSessions+1).Scan(&global, &subject)
		if err != nil {
			return err
		}
		if subject >= businessSubjectSessions {
			return ErrQuota
		}
		if global >= businessSessions {
			return ErrOverload
		}
		token, err := auth.RandomToken()
		if err != nil {
			return err
		}
		sid := "s_" + token
		if conversation == "" {
			token, err = auth.RandomToken()
			if err != nil {
				return err
			}
			conversation = "conv_" + token
			if _, err = tx.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_business_conversations(id,tenant_id,user_id,created_at) VALUES ($1,$2,$3,clock_timestamp())`, conversation, p.TenantID, p.UserID); err != nil {
				return err
			}
		}
		var now time.Time
		if err = tx.QueryRowContext(ctx, `SELECT greatest(clock_timestamp(),(SELECT created_at+interval '1 microsecond' FROM `+d.schema+`.web_sessions WHERE tenant_id=$1 AND user_id=$2 AND conversation_id=$3 AND kind='business' ORDER BY created_at DESC,id DESC LIMIT 1))`, p.TenantID, p.UserID, conversation).Scan(&now); err != nil {
			return err
		}
		work := filepath.Join(root, sid, "work")
		start, err := json.Marshal(session.SessionStart{ID: sid, WorkDir: work, Model: model, FormatVersion: session.FormatVersion})
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_sessions(id,tenant_id,user_id,created_at,model,head_seq,kind,conversation_id,business_workdir) VALUES ($1,$2,$3,$4,$5,1,'business',$6,$7)`, sid, p.TenantID, p.UserID, now, model, conversation, work); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_events(session_id,seq,event_type,ts,data) VALUES ($1,1,$2,$3,$4)`, sid, session.TypeSessionStart, now, start); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_business_budgets(session_id,tenant_id,user_id,conversation_id,deployment_id,root_tokens,route_tokens,readonly_tokens,root_calls,route_calls,readonly_calls) VALUES ($1,$2,$3,$4,$5,360000,120000,240000,3,1,2)`, sid, p.TenantID, p.UserID, conversation, id.DeploymentID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_business_creations(tenant_id,user_id,idempotency_key,fingerprint,session_id,conversation_id) VALUES ($1,$2,$3,$4,$5,$6)`, p.TenantID, p.UserID, key, fingerprint[:], sid, conversation); err != nil {
			return err
		}
		result = SessionDTO{ID: sid, CreatedAt: now.UTC(), Mode: BusinessMode, ConversationID: conversation}
		return tx.Commit()
	})
	if err != nil {
		return SessionDTO{}, err
	}
	return result, nil
}

func (d *DB) authorizeBusinessConversation(ctx context.Context, q rowQuerier, p auth.Principal, conversation string) error {
	var found string
	err := q.QueryRowContext(ctx, `SELECT id FROM `+d.schema+`.web_business_conversations WHERE id=$1 AND tenant_id=$2 AND user_id=$3`, conversation, p.TenantID, p.UserID).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return workspace.ErrNotFound
	}
	return err
}

func (d *DB) AcceptBusinessRun(ctx context.Context, permit *scheduler.Permit, p auth.Principal, sid, key, prompt, selection, prior, model string, limits QueueLimits) (AcceptedRun, error) {
	var a AcceptedRun
	if !p.Valid() || !workspace.ValidSessionID(sid) {
		return a, workspace.ErrNotFound
	}
	if !keyPattern.MatchString(key) || !limits.valid() || !validPrompt(prompt) || len(prompt) > BusinessPromptBytes || (prior != "" && !ValidContextVersion(prior)) || (selection != "" && !businessGrantPart.MatchString(selection)) {
		return a, ErrRunInput
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	err := permit.Use(ctx, func(id scheduler.Identity) error {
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
		s, err := d.lockOwnedSession(ctx, tx, p, sid)
		if err != nil {
			return err
		}
		if s.kind != "business" {
			return ErrBusinessKind
		}
		fp := businessFingerprint(BusinessMode, prompt, selection, prior)
		var stored []byte
		err = tx.QueryRowContext(ctx, `SELECT fingerprint,run_id,response FROM `+d.schema+`.web_run_acceptances WHERE tenant_id=$1 AND user_id=$2 AND session_id=$3 AND idempotency_key=$4`, p.TenantID, p.UserID, sid, key).Scan(&stored, &a.RunID, &a.Response)
		if err == nil {
			if !bytes.Equal(stored, fp[:]) {
				return ErrIdempotencyConflict
			}
			if err = decodeAcceptance(a.Response, sid, a.RunID); err != nil {
				return err
			}
			a.Replayed = true
			return tx.Commit()
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if s.recovery {
			return ErrRecoveryRequired
		}
		var used bool
		if err = tx.QueryRowContext(ctx, `SELECT archived_at IS NOT NULL OR accepted_at IS NOT NULL
			FROM `+d.schema+`.web_business_budgets WHERE session_id=$1`, sid).Scan(&used); err != nil {
			return err
		}
		if used {
			return ErrBusinessSessionUsed
		}
		// An unused session may predate a backend switch. Keep accepted replays above independent of the current deployment.
		if s.model != model {
			return ErrBusinessContext
		}
		if err = d.checkQueueCapacity(ctx, tx, p, sid, limits); err != nil {
			return err
		}
		var cap, capVersion any
		var draft []byte
		if prior != "" {
			var name string
			var version int64
			err = tx.QueryRowContext(ctx, `UPDATE `+d.schema+`.web_business_drafts SET consumed_by=$5 WHERE version=$1 AND tenant_id=$2 AND user_id=$3 AND conversation_id=$4 AND consumed_by IS NULL RETURNING capability,capability_version,data`, prior, p.TenantID, p.UserID, s.conversation, sid).Scan(&name, &version, &draft)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrBusinessContext
			}
			if err != nil {
				return err
			}
			cap, capVersion = name, version
		}
		var now, deadline time.Time
		err = tx.QueryRowContext(ctx, `UPDATE `+d.schema+`.web_business_budgets b SET accepted_at=t.now,deadline=t.now+interval '2 minutes' FROM (SELECT clock_timestamp() AS now) t WHERE b.session_id=$1 AND b.deployment_id=$2 AND b.accepted_at IS NULL AND b.archived_at IS NULL RETURNING b.accepted_at,b.deadline`, sid, id.DeploymentID).Scan(&now, &deadline)
		if err != nil {
			return err
		}
		token, err := auth.RandomToken()
		if err != nil {
			return err
		}
		a.RunID = "r_" + token
		a.Response, err = json.Marshal(platformrun.Snapshot{ID: a.RunID, SessionID: sid, Version: "1", Status: platformrun.Queued, CreatedAt: now.UTC(), RecordedUsage: platformrun.RecordedUsage{Completeness: "unknown"}})
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_runs(id,session_id,created_at,status,version,deployment_id,prompt,session_kind,business_stage,business_budget_session,business_deadline,capability,capability_version,business_draft,selection_requested) VALUES ($1,$2,$3,'queued',1,$4,$5,'business',1,$2,$6,$7,$8,$9,$10)`, a.RunID, sid, now, id.DeploymentID, []byte(prompt), deadline, cap, capVersion, draft, selection != ""); err != nil {
			return err
		}
		// Resolve only after inserting the route (queue -> session -> run -> grant).
		// A stale selection remains unbound even if access is granted later.
		if selection != "" {
			g, err := d.resolveSelection(ctx, tx, p, selection)
			if err != nil {
				return err
			}
			const selectionVersion = 1
			if prior != "" && (cap != g.Capability || capVersion != int64(selectionVersion)) {
				return ErrBusinessContext
			}
			if g.valid() {
				_, err = tx.ExecContext(ctx, `UPDATE `+d.schema+`.web_runs SET capability=$2,capability_version=$3,business_resource_key=$4,business_grant_version=$5,business_resource_version=$6,business_policy_version=$7 WHERE id=$1`, a.RunID, g.Capability, selectionVersion, g.ResourceKey, g.GrantVersion, g.ResourceVersion, g.PolicyVersion)
				if err != nil {
					return err
				}
			}
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_run_acceptances(tenant_id,user_id,session_id,idempotency_key,fingerprint,run_id,response,accepted_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`, p.TenantID, p.UserID, sid, key, fp[:], a.RunID, a.Response, now); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return AcceptedRun{}, err
	}
	return a, nil
}
