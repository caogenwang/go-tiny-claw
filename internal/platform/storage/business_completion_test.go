package storage

import (
	"context"
	"errors"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	platformrun "github.com/caogenwang/go-tiny-claw/internal/platform/run"
)

func TestBusinessCompletionRejectsMismatchedEvidence(t *testing.T) {
	c := lockedCompletion{
		owner: auth.Principal{TenantID: "tenant", UserID: "user"}, sessionID: "session",
		binding: RunBinding{RunID: "child", DeploymentID: "deployment", InstanceID: "instance", Generation: "generation"},
		before:  10, head: 15, current: platformrun.CancelRequested, terminal: platformrun.Succeeded,
	}
	ref := businessEvidenceRef{owner: c.owner, sessionID: c.sessionID, binding: c.binding, beforeSeq: c.before, endSeq: c.head}
	var d DB
	// A persisted late cancel does not need a grant lookup and publishes only
	// the fixed notice. A bad reference must not be hidden even by cancellation.
	selection := businessSelection{requested: true}
	if got, err := d.decideBusinessCompletion(context.Background(), nil, c, selection, &ref); err != nil || got != platformrun.BusinessUnavailableCanceled {
		t.Fatal(got, err)
	}
	for name, change := range map[string]func(*businessEvidenceRef){
		"wrong tenant":     func(r *businessEvidenceRef) { r.owner.TenantID = "other" },
		"wrong user":       func(r *businessEvidenceRef) { r.owner.UserID = "other" },
		"wrong session":    func(r *businessEvidenceRef) { r.sessionID = "other" },
		"parent run":       func(r *businessEvidenceRef) { r.binding.RunID = "parent" },
		"wrong deployment": func(r *businessEvidenceRef) { r.binding.DeploymentID = "other" },
		"wrong instance":   func(r *businessEvidenceRef) { r.binding.InstanceID = "other" },
		"old generation":   func(r *businessEvidenceRef) { r.binding.Generation = "old" },
		"old origin":       func(r *businessEvidenceRef) { r.beforeSeq-- },
		"stale end":        func(r *businessEvidenceRef) { r.endSeq-- },
		"future end":       func(r *businessEvidenceRef) { r.endSeq++ },
	} {
		t.Run(name, func(t *testing.T) {
			altered := ref
			change(&altered)
			got, err := d.decideBusinessCompletion(context.Background(), nil, c, selection, &altered)
			if !errors.Is(err, ErrExecution) || got != platformrun.BusinessPublishNothing {
				t.Fatal(got, err)
			}
		})
	}
	c.head = c.before
	ref.endSeq = c.head
	if err := c.checkBusinessEvidence(ref); !errors.Is(err, ErrExecution) {
		t.Fatal("empty interval admitted", err)
	}
}

func TestBusinessCompletionSeparatesMissingAndUnresolvedSelection(t *testing.T) {
	var d DB
	c := lockedCompletion{
		owner: auth.Principal{TenantID: "tenant", UserID: "user"}, sessionID: "session",
		binding: RunBinding{RunID: "route", DeploymentID: "deployment", InstanceID: "instance", Generation: "generation"},
		before:  1, head: 5, current: platformrun.Running, terminal: platformrun.Succeeded,
	}
	ref := businessEvidenceRef{owner: c.owner, sessionID: c.sessionID, binding: c.binding, beforeSeq: c.before, endSeq: c.head}
	for _, tc := range []struct {
		name      string
		selection businessSelection
		ref       *businessEvidenceRef
		want      platformrun.BusinessPublication
		wantErr   bool
	}{
		{"missing selection permits verified clarification", businessSelection{}, &ref, platformrun.BusinessPublishVerified, false},
		{"missing evidence is a precheck failure", businessSelection{}, nil, platformrun.BusinessUnavailablePrecheck, false},
		{"supplied but unresolved selection is unavailable", businessSelection{requested: true}, &ref, platformrun.BusinessUnavailableAuthorization, false},
		{"authorization takes precedence over missing evidence", businessSelection{requested: true}, nil, platformrun.BusinessUnavailableAuthorization, false},
		{"malformed persisted grant is a storage error", businessSelection{requested: true, grant: &businessGrantBinding{grantVersion: 1}}, &ref, platformrun.BusinessPublishNothing, true},
		{"grant without a selection is a storage error", businessSelection{grant: &businessGrantBinding{capability: "receipt", resourceKey: "case.1", grantVersion: 1, resourceVersion: "v1", policyVersion: "p1"}}, &ref, platformrun.BusinessPublishNothing, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := d.decideBusinessCompletion(context.Background(), nil, c, tc.selection, tc.ref)
			if got != tc.want || (tc.wantErr && !errors.Is(err, ErrExecution)) || (!tc.wantErr && err != nil) {
				t.Fatal(got, err)
			}
		})
	}
}

func TestBusinessGrantComparisonChecksEveryVersion(t *testing.T) {
	binding := businessGrantBinding{capability: "receipt", resourceKey: "case.1", grantVersion: 1, resourceVersion: "v1", policyVersion: "p1"}
	current := businessGrantState{allowed: true, grantVersion: 1, resourceVersion: "v1", policyVersion: "p1"}
	if !binding.valid() || binding.compare(current) != platformrun.BusinessAuthorizationCurrent {
		t.Fatal("matching grant rejected")
	}
	for _, changed := range []businessGrantState{
		{},
		{allowed: false, grantVersion: 1, resourceVersion: "v1", policyVersion: "p1"},
		{allowed: true, grantVersion: 3, resourceVersion: "v1", policyVersion: "p1"},
		{allowed: true, grantVersion: 1, resourceVersion: "v2", policyVersion: "p1"},
		{allowed: true, grantVersion: 1, resourceVersion: "v1", policyVersion: "p2"},
	} {
		if binding.compare(changed) != platformrun.BusinessAuthorizationChanged {
			t.Fatalf("changed grant accepted: %+v", changed)
		}
	}
}
