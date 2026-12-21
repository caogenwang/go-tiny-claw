package run

import (
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/session"
)

func TestBusinessPublicationAfterCompletion(t *testing.T) {
	closed := CompletionEvidence{ExecutorStopped: true, CloseConfirmed: true}
	for _, tc := range []struct {
		name, current, ending string
		evidence              CompletionEvidence
		authorization         BusinessAuthorization
		verified              bool
		want                  BusinessPublication
		reason                string
	}{
		{"late cancel wins over changed grant and failed precheck", CancelRequested, session.ReasonModelStopped, closed, BusinessAuthorizationChanged, false, BusinessUnavailableCanceled, "canceled"},
		{"late cancel blocks verified candidate", CancelRequested, session.ReasonModelStopped, closed, BusinessAuthorizationCurrent, true, BusinessUnavailableCanceled, "canceled"},
		{"revoke before commit", Running, session.ReasonModelStopped, closed, BusinessAuthorizationChanged, true, BusinessUnavailableAuthorization, "authorization_changed"},
		{"stale reference wins over precheck failure", Running, session.ReasonModelStopped, closed, BusinessAuthorizationChanged, false, BusinessUnavailableAuthorization, "authorization_changed"},
		{"no candidate", Running, session.ReasonModelStopped, closed, BusinessAuthorizationCurrent, false, BusinessUnavailablePrecheck, "precheck_failed"},
		{"authorized verified candidate", Running, session.ReasonModelStopped, closed, BusinessAuthorizationCurrent, true, BusinessPublishVerified, ""},
		{"verified clarification without selection", Running, session.ReasonModelStopped, closed, BusinessAuthorizationNotRequired, true, BusinessPublishVerified, ""},
		{"failure discards verified candidate", Running, session.ReasonError, closed, BusinessAuthorizationCurrent, true, BusinessPublishNothing, ""},
		{"interruption discards verified candidate", Running, session.ReasonModelStopped, CompletionEvidence{ExecutorStopped: true}, BusinessAuthorizationCurrent, true, BusinessPublishNothing, ""},
		{"canceled terminal has no projection", CancelRequested, session.ReasonError, CompletionEvidence{ExecutorStopped: true, CloseConfirmed: true, UserCanceled: true}, BusinessAuthorizationChanged, true, BusinessPublishNothing, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, _, err := Completion(tc.current, 1, 5, endingPair(tc.ending), tc.evidence)
			if err != nil {
				t.Fatal(err)
			}
			got, err := DecideBusinessPublication(tc.current, status, tc.authorization, tc.verified)
			if err != nil || got != tc.want || got.UnavailableReason() != tc.reason {
				t.Fatalf("decision=%v reason=%q err=%v", got, got.UnavailableReason(), err)
			}
		})
	}
}

func TestBusinessPublicationRejectsUnconfirmedState(t *testing.T) {
	for _, tc := range []struct {
		current, terminal string
		authorization     BusinessAuthorization
	}{
		{Running, Succeeded, BusinessAuthorizationUnchecked},
		{Running, Succeeded, BusinessAuthorization(255)},
		{Running, Queued, BusinessAuthorizationCurrent},
		{Queued, Succeeded, BusinessAuthorizationCurrent},
		{Succeeded, Succeeded, BusinessAuthorizationCurrent},
		{Running, Canceled, BusinessAuthorizationCurrent},
	} {
		decision, err := DecideBusinessPublication(tc.current, tc.terminal, tc.authorization, true)
		if err == nil || decision != BusinessPublishNothing {
			t.Fatalf("invalid state accepted: %+v; decision=%v err=%v", tc, decision, err)
		}
	}
}
