package run

import "errors"

// BusinessAuthorization is the outcome of a trusted authorization check in
// the finalization transaction. No reference must be distinguished from a
// supplied reference that was never authorized, has expired, or has changed.
type BusinessAuthorization uint8

const (
	BusinessAuthorizationUnchecked BusinessAuthorization = iota
	BusinessAuthorizationNotRequired
	BusinessAuthorizationCurrent
	BusinessAuthorizationChanged
)

// BusinessPublication is an internal decision, not a public projection. Only
// BusinessPublishVerified permits writing a candidate, draft or child Run.
type BusinessPublication uint8

const (
	BusinessPublishNothing BusinessPublication = iota
	BusinessPublishVerified
	BusinessUnavailableCanceled
	BusinessUnavailableAuthorization
	BusinessUnavailablePrecheck
)

// UnavailableReason returns the only data allowed in an unavailable result.
// It is empty for decisions that do not produce that result.
func (p BusinessPublication) UnavailableReason() string {
	switch p {
	case BusinessUnavailableCanceled:
		return "canceled"
	case BusinessUnavailableAuthorization:
		return "authorization_changed"
	case BusinessUnavailablePrecheck:
		return "precheck_failed"
	default:
		return ""
	}
}

// DecideBusinessPublication does not determine the Run terminal status. The
// caller must pass the persisted status under lock and the result of Completion
// after validating the execution binding and event interval. An inconsistent
// binding or interval is a persistence error, never a precheck failure.
// candidateVerified means a bounded result, draft or derivation was verified
// and is still eligible for the transaction. A missing candidate fails closed.
func DecideBusinessPublication(current, terminal string, authorization BusinessAuthorization, candidateVerified bool) (BusinessPublication, error) {
	if (current != Running && current != CancelRequested) || !Terminal(terminal) || !CanTransition(current, terminal) {
		return BusinessPublishNothing, errors.New("invalid business finalization transition")
	}
	if terminal != Succeeded {
		return BusinessPublishNothing, nil
	}
	// Completion can find a real success even if cancellation won the database
	// race. Preserve that terminal state but prohibit any business publication.
	if current == CancelRequested {
		return BusinessUnavailableCanceled, nil
	}
	switch authorization {
	case BusinessAuthorizationChanged:
		return BusinessUnavailableAuthorization, nil
	case BusinessAuthorizationNotRequired, BusinessAuthorizationCurrent:
		if !candidateVerified {
			return BusinessUnavailablePrecheck, nil
		}
		return BusinessPublishVerified, nil
	default:
		return BusinessPublishNothing, errors.New("business finalization requires a checked authorization outcome")
	}
}
