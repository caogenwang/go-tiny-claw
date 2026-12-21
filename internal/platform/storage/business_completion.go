package storage

import (
	"context"
	"database/sql"
	"errors"
	"regexp"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	platformrun "github.com/caogenwang/go-tiny-claw/internal/platform/run"
)

// businessEvidenceRef identifies the exact committed interval used for a
// verified candidate. It never carries model output, raw evidence or authority.
type businessEvidenceRef struct {
	owner             auth.Principal
	sessionID         string
	binding           RunBinding
	beforeSeq, endSeq int64
}

func (c lockedCompletion) checkBusinessEvidence(ref businessEvidenceRef) error {
	if ref.owner != c.owner || ref.sessionID != c.sessionID || ref.binding != c.binding ||
		ref.beforeSeq != c.before || c.before < 1 || c.head <= c.before || ref.endSeq != c.head {
		return ErrExecution
	}
	return nil
}

// businessSelection is read from the locked Run, not from the precomputation.
// requested with no grant records that a reference was supplied but could not
// be resolved with authorization. Later grants cannot revive that selection.
type businessSelection struct {
	requested bool
	grant     *businessGrantBinding
}

type businessGrantBinding struct {
	capability      string
	resourceKey     string
	grantVersion    int64
	resourceVersion string
	policyVersion   string
}

var (
	businessNamespace = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	businessGrantPart = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)
)

func (b businessGrantBinding) valid() bool {
	return b.grantVersion > 0 && businessNamespace.MatchString(b.capability) && businessGrantPart.MatchString(b.resourceKey) &&
		businessGrantPart.MatchString(b.resourceVersion) && businessGrantPart.MatchString(b.policyVersion)
}

type businessGrantState struct {
	allowed         bool
	grantVersion    int64
	resourceVersion string
	policyVersion   string
}

func (b businessGrantBinding) compare(current businessGrantState) platformrun.BusinessAuthorization {
	if !current.allowed || current.grantVersion != b.grantVersion || current.resourceVersion != b.resourceVersion || current.policyVersion != b.policyVersion {
		return platformrun.BusinessAuthorizationChanged
	}
	return platformrun.BusinessAuthorizationCurrent
}

// lockBusinessAuthorization follows queue -> session -> run -> grant in the
// finalization transaction. Lock by stable key, not by the old version, and
// hold the lock through commit. Revocation/version writers must not acquire the
// earlier locks. The same consistency rule applies to any future grant writer.
func (d *DB) lockBusinessAuthorization(ctx context.Context, tx *sql.Tx, c lockedCompletion, selection businessSelection) (platformrun.BusinessAuthorization, error) {
	b := selection.grant
	if b == nil {
		if selection.requested {
			return platformrun.BusinessAuthorizationChanged, nil
		}
		return platformrun.BusinessAuthorizationNotRequired, nil
	}
	var current businessGrantState
	err := tx.QueryRowContext(ctx, `SELECT allowed,grant_version,resource_version,policy_version
		FROM `+d.schema+`.web_business_grants WHERE tenant_id=$1 AND user_id=$2 AND capability=$3 AND resource_key=$4 FOR UPDATE`,
		c.owner.TenantID, c.owner.UserID, b.capability, b.resourceKey).
		Scan(&current.allowed, &current.grantVersion, &current.resourceVersion, &current.policyVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return platformrun.BusinessAuthorizationChanged, nil
	}
	if err != nil {
		return platformrun.BusinessAuthorizationUnchecked, err
	}
	return b.compare(current), nil
}

// decideBusinessCompletion prepares the publication decision only. It is not
// yet invoked by FinalizeRun. Never expose the decision or write a candidate
// outside the same transaction that confirmed the bound completion and grant.
// nil verified means there is no candidate after precomputation; an interval
// mismatch is instead a persistence error, even if cancellation was requested.
func (d *DB) decideBusinessCompletion(ctx context.Context, tx *sql.Tx, c lockedCompletion, selection businessSelection, verified *businessEvidenceRef) (platformrun.BusinessPublication, error) {
	if b := selection.grant; b != nil && (!selection.requested || !b.valid() || !c.owner.Valid()) {
		return platformrun.BusinessPublishNothing, ErrExecution
	}
	if verified != nil {
		if err := c.checkBusinessEvidence(*verified); err != nil {
			return platformrun.BusinessPublishNothing, err
		}
	}
	authorization := platformrun.BusinessAuthorizationUnchecked
	if c.terminal == platformrun.Succeeded && c.current == platformrun.Running {
		var err error
		authorization, err = d.lockBusinessAuthorization(ctx, tx, c, selection)
		if err != nil {
			return platformrun.BusinessPublishNothing, err
		}
	}
	return platformrun.DecideBusinessPublication(c.current, c.terminal, authorization, verified != nil)
}
