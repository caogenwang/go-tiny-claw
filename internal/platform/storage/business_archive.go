package storage

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// Reserve one bounded cold slot per round, including its later creation fence.
// 40 daily cohorts cover the 7-day projection and 30-day retirement windows.
const (
	businessColdSessions        = 40 * businessSessions
	businessColdSubjectSessions = 40 * businessSubjectSessions
)

// ArchiveBusiness advances at most one round per transaction. A lost commit
// acknowledgement never causes a counter decrement or execution on retry:
// eligibility and capacity are derived from committed rows under queue_guard.
func (d *DB) ArchiveBusiness(ctx context.Context, permit *scheduler.Permit) (string, error) {
	ctx, cancel := d.operation(ctx)
	defer cancel()
	var sid string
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
		if _, err = tx.ExecContext(ctx, `DELETE FROM `+d.schema+`.web_business_retired WHERE deployment_id=$1 AND expires_at<=statement_timestamp()`, id.DeploymentID); err != nil {
			return err
		}
		var p auth.Principal
		var closed time.Time
		var archived, accepted bool
		// The guard excludes admission, derivation and finalization. A concurrent
		// cancellation can only move an excluded active round into a later sweep.
		err = tx.QueryRowContext(ctx, `WITH cold AS (
   SELECT tenant_id,user_id FROM `+d.schema+`.web_business_budgets WHERE deployment_id=$1 AND archived_at IS NOT NULL
   UNION ALL SELECT tenant_id,user_id FROM `+d.schema+`.web_business_retired WHERE deployment_id=$1
  ) SELECT b.session_id,b.tenant_id,b.user_id,b.archived_at IS NOT NULL,b.accepted_at IS NOT NULL,
   CASE WHEN b.accepted_at IS NULL THEN s.created_at ELSE r.last_end END AS closed
   FROM `+d.schema+`.web_business_budgets b JOIN `+d.schema+`.web_sessions s ON s.id=b.session_id
   CROSS JOIN LATERAL (SELECT max(finished_at) last_end, count(*) FILTER (WHERE finished_at IS NULL OR status NOT IN ('succeeded','failed','canceled')) unsafe FROM `+d.schema+`.web_runs WHERE session_id=b.session_id) r
   WHERE b.deployment_id=$1 AND NOT s.recovery_required AND r.unsafe=0
   AND NOT EXISTS (SELECT 1 FROM `+d.schema+`.web_business_allocations a WHERE a.session_id=s.id)
   AND (b.purge_after<=statement_timestamp() OR (b.archived_at IS NULL AND
    (CASE WHEN b.accepted_at IS NULL THEN s.created_at ELSE r.last_end END)<=statement_timestamp()-interval '24 hours'
    AND (SELECT count(*) FROM cold)<$2 AND (SELECT count(*) FROM cold WHERE tenant_id=b.tenant_id AND user_id=b.user_id)<$3))
   ORDER BY b.purge_after NULLS LAST,closed,b.session_id LIMIT 1`, id.DeploymentID, businessColdSessions, businessColdSubjectSessions).Scan(&sid, &p.TenantID, &p.UserID, &archived, &accepted, &closed)
		if errors.Is(err, sql.ErrNoRows) {
			return tx.Commit()
		}
		if err != nil {
			return err
		}
		s, err := d.lockOwnedSession(ctx, tx, p, sid)
		if err != nil {
			return err
		}
		if s.recovery || s.kind != "business" || !p.Valid() {
			return session.ErrCorrupt
		}
		if _, err = d.readAuthorization(ctx, tx, p, sid, true); err != nil {
			return err
		}
		if err = d.checkArchiveRound(ctx, tx, p, sid, s.head, accepted, archived); err != nil {
			return err
		}
		if archived {
			err = d.retireBusiness(ctx, tx, sid, s.conversation)
		} else {
			err = d.freezeBusiness(ctx, tx, sid, s.head, closed)
			if err == nil {
				err = d.checkArchiveRound(ctx, tx, p, sid, s.head, accepted, true)
			}
		}
		if err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return "", err
	}
	return sid, nil
}

func (d *DB) checkArchiveRound(ctx context.Context, tx *sql.Tx, p auth.Principal, sid string, head int64, accepted, archived bool) error {
	var n, admissions int64
	err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM `+d.schema+`.web_events WHERE session_id=$1),
  (SELECT count(*) FROM `+d.schema+`.web_run_acceptances WHERE session_id=$1)`, sid).Scan(&n, &admissions)
	if err != nil {
		return err
	}
	if (!archived && n != head) || (archived && n != 1) || (!accepted && admissions != 0) || (accepted && admissions != 1) {
		return session.ErrCorrupt
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,business_stage FROM `+d.schema+`.web_runs WHERE session_id=$1 ORDER BY business_stage FOR UPDATE`, sid)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var rid string
		var stage int
		if err = rows.Scan(&rid, &stage); err != nil {
			return err
		}
		if stage != len(ids)+1 {
			return session.ErrCorrupt
		}
		ids = append(ids, rid)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if accepted != (len(ids) > 0) {
		return session.ErrCorrupt
	}
	cursor := int64(1)
	for i, rid := range ids {
		snap, err := d.readRunState(ctx, tx, p, rid)
		if err != nil {
			return err
		}
		if !run.Terminal(snap.Status) || snap.Status == run.Interrupted || snap.Validate() != nil {
			return session.ErrCorrupt
		}
		r := snap.EventRange
		if r.BeforeSeq != nil && *r.BeforeSeq != strconv.FormatInt(cursor, 10) {
			return session.ErrCorrupt
		}
		if r.EndSeq != nil {
			cursor, err = strconv.ParseInt(*r.EndSeq, 10, 64)
			if err != nil {
				return session.ErrCorrupt
			}
		}
		result, err := d.readBusinessResult(ctx, tx, p, snap)
		if err != nil {
			return err
		}
		if (snap.Status == run.Succeeded) != (result != nil) {
			return session.ErrCorrupt
		}
		if i == 0 && len(ids) == 2 && result == nil {
			return session.ErrCorrupt
		}
		if archived {
			snap.RecordedUsage, err = d.runUsage(ctx, tx, p, rid)
			if err != nil {
				return err
			}
			if snap.Validate() != nil {
				return session.ErrCorrupt
			}
		} else {
			usage, err := d.rawRunUsage(ctx, tx, p, rid)
			if err != nil {
				return err
			}
			if err = changed(tx.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_business_usage(session_id,run_id,run_version,before_seq,start_seq,end_seq,completeness,prompt_tokens,completion_tokens)
    SELECT session_id,id,version,before_seq,start_seq,end_seq,$2,$3,$4 FROM `+d.schema+`.web_runs WHERE id=$1`, rid, usage.Completeness, usage.PromptTokens, usage.CompletionTokens)); err != nil {
				return err
			}
		}
	}
	if cursor != head {
		return session.ErrCorrupt
	}
	return nil
}

func (d *DB) freezeBusiness(ctx context.Context, tx *sql.Tx, sid string, head int64, closed time.Time) error {
	// Keep session/start for owner authorization. A zero-length bytea is an
	// unusable tombstone for the v6 NOT NULL child binding, never a JSON object.
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+d.schema+`.web_events WHERE session_id=$1 AND seq>1`, sid); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+d.schema+`.web_business_drafts WHERE session_id=$1`, sid); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE `+d.schema+`.web_runs SET prompt=NULL,business_draft=NULL,business_binding=CASE WHEN business_stage=2 THEN ''::bytea END WHERE session_id=$1`, sid); err != nil {
		return err
	}
	return changed(tx.ExecContext(ctx, `UPDATE `+d.schema+`.web_business_budgets SET archived_at=clock_timestamp(),archived_head=$2,purge_after=$3 WHERE session_id=$1 AND archived_at IS NULL`, sid, head, closed.Add(7*24*time.Hour)))
}

func (d *DB) retireBusiness(ctx context.Context, tx *sql.Tx, sid, conversation string) error {
	if err := changed(tx.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_business_retired(tenant_id,user_id,idempotency_key,fingerprint,session_id,deployment_id,expires_at)
  SELECT c.tenant_id,c.user_id,c.idempotency_key,c.fingerprint,c.session_id,b.deployment_id,clock_timestamp()+interval '720 hours'
  FROM `+d.schema+`.web_business_creations c JOIN `+d.schema+`.web_business_budgets b USING(session_id) WHERE c.session_id=$1 AND b.purge_after<=clock_timestamp()`, sid)); err != nil {
		return err
	}
	// A consumed draft cannot be made available again by deleting its consumer.
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+d.schema+`.web_business_drafts WHERE session_id=$1 OR consumed_by=$1`, sid); err != nil {
		return err
	}
	for _, table := range []string{"web_business_results", "web_business_usage", "web_run_acceptances", "web_events", "web_runs", "web_business_creations", "web_business_budgets"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+d.schema+`.`+table+` WHERE session_id=$1`, sid); err != nil {
			return err
		}
	}
	if err := changed(tx.ExecContext(ctx, `DELETE FROM `+d.schema+`.web_sessions WHERE id=$1 AND kind='business'`, sid)); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM `+d.schema+`.web_business_conversations WHERE id=$1 AND NOT EXISTS (SELECT 1 FROM `+d.schema+`.web_sessions WHERE conversation_id=$1)`, conversation)
	return err
}
