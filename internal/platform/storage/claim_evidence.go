package storage

import (
	"context"
	"database/sql"
	"errors"

	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

var ErrClaimEvidenceTooLarge = errors.New("claimed run evidence exceeds precomputation limits")

const (
	maxClaimEvidenceEvents = 4096
	maxClaimEvidenceBytes  = 4 << 20
)

// ClaimedEvidence is a private, committed snapshot for precomputation before
// the Store closes. It is not a terminal ACK or a wire response.
type ClaimedEvidence struct {
	Events []session.Event
	EndSeq int64
}

// ReadClaimedEvidence accepts only the live execution binding and the persisted
// claim origin. It reads all or none of that run's committed events, checking
// length and attribution before materializing payloads in the same snapshot.
func (d *DB) ReadClaimedEvidence(ctx context.Context, permit *scheduler.Permit, claim ClaimedRun) (ClaimedEvidence, error) {
	if !claim.Owner.Valid() || !workspace.ValidSessionID(claim.SessionID) || !claim.Binding.valid() || claim.BeforeSeq < 1 {
		return ClaimedEvidence{}, ErrExecution
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	var result ClaimedEvidence
	err := permit.Use(ctx, func(id scheduler.Identity) error {
		b := claim.Binding
		if b.DeploymentID != id.DeploymentID || b.InstanceID != id.InstanceID || b.Generation != id.Generation {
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
		s := EventStore{db: d, owner: claim.Owner, sid: claim.SessionID, binding: &b}
		head, recovery, err := s.sessionHead(ctx, tx, false)
		if err != nil {
			return err
		}
		if recovery {
			return ErrExecution
		}
		if _, err := s.checkRun(ctx, tx, head, false); err != nil {
			return err
		}
		var before int64
		if err := tx.QueryRowContext(ctx, `SELECT before_seq FROM `+d.schema+`.web_runs WHERE id=$1`, b.RunID).Scan(&before); err != nil {
			return err
		}
		if before != claim.BeforeSeq || head < before {
			return ErrExecution
		}
		if head-before > maxClaimEvidenceEvents {
			return ErrClaimEvidenceTooLarge
		}
		var count, attributed, size int64
		if err := tx.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER (WHERE run_id=$4),COALESCE(sum(octet_length(data)),0)
			FROM `+d.schema+`.web_events WHERE session_id=$1 AND seq>$2 AND seq<=$3`, claim.SessionID, before, head, b.RunID).Scan(&count, &attributed, &size); err != nil {
			return err
		}
		if count != head-before || attributed != count {
			return session.ErrCorrupt
		}
		if size > maxClaimEvidenceBytes {
			return ErrClaimEvidenceTooLarge
		}
		events, err := d.readEvents(ctx, tx, claim.SessionID, before, head, maxClaimEvidenceEvents)
		if err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		result = ClaimedEvidence{Events: events, EndSeq: head}
		return nil
	})
	if err != nil {
		return ClaimedEvidence{}, err
	}
	return result, nil
}
