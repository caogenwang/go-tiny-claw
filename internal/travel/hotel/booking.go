package hotel

import (
	"fmt"
	"strings"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/travel/workflowrecord"
)

const MockBooked = "mock_booked"

// BookingSnapshot freezes the selected offer and the query it satisfied.
type BookingSnapshot struct {
	Query SearchQuery `json:"query"`
	Offer Offer       `json:"offer"`
}

// Booking is the host-owned Mock booking state. Its transitions perform no I/O.
type Booking struct {
	Meta     workflowrecord.Meta `json:"meta"`
	Snapshot BookingSnapshot     `json:"snapshot"`
}

// NewBooking takes a recommendation already verified by Validate.
func NewBooking(owner string, ref workflowrecord.Ref, outcome Outcome, now time.Time) (Booking, error) {
	meta := workflowrecord.Meta{Owner: owner, Ref: ref, Status: workflowrecord.AwaitingConfirmation}
	if err := meta.Check(owner, ref); err != nil {
		return Booking{}, err
	}
	if outcome.Kind != "recommend" || outcome.Query == nil || outcome.Offer == nil || len(outcome.Missing) != 0 {
		return Booking{}, workflowrecord.ErrPayload
	}
	snapshot := BookingSnapshot{Query: *outcome.Query, Offer: *outcome.Offer}
	if err := snapshot.check(now); err != nil {
		return Booking{}, err
	}
	meta.Record("prepared", now)
	return Booking{Meta: meta, Snapshot: snapshot}, nil
}

func (b *Booking) Current() *workflowrecord.Meta { return &b.Meta }

func (b Booking) Payload() any { return b.Snapshot }

func (s BookingSnapshot) check(now time.Time) error {
	if err := s.Query.validate(now); err != nil {
		return fmt.Errorf("%w: %v", workflowrecord.ErrPayload, err)
	}
	if !s.Offer.ExpiresAt.After(now) {
		return fmt.Errorf("%w: 酒店报价已过期", workflowrecord.ErrPayload)
	}
	// Even if free cancellation was optional in the search, a deadline shown
	// as part of the selected offer is a condition the user confirmed.
	if (s.Query.FreeCancel || !s.Offer.FreeCancelUntil.IsZero()) && !s.Offer.FreeCancelUntil.After(now) {
		return fmt.Errorf("%w: 酒店免费取消条件已失效", workflowrecord.ErrPayload)
	}
	if !s.Offer.matches(s.Query, now) {
		return fmt.Errorf("%w: 酒店报价不满足已核验查询", workflowrecord.ErrPayload)
	}
	return nil
}

// Confirm binds the first intent to the exact reviewed booking snapshot.
func (b *Booking) Confirm(actor string, ref workflowrecord.Ref, intentID string, now time.Time) (bool, error) {
	if err := b.Meta.Check(actor, ref); err != nil {
		return false, err
	}
	switch b.Meta.Status {
	case workflowrecord.Confirmed, workflowrecord.Unknown, MockBooked:
		if b.hasIntent() {
			return false, nil // Keep the original intent across confirmation retries.
		}
		return false, workflowrecord.ErrState
	case workflowrecord.AwaitingConfirmation:
		if b.Meta.Intent != nil || b.Meta.Receipt != nil || strings.TrimSpace(intentID) == "" {
			return false, workflowrecord.ErrState
		}
	default:
		return false, workflowrecord.ErrState
	}
	if err := b.Snapshot.check(now); err != nil {
		return false, err
	}
	b.Meta.Intent = &workflowrecord.Intent{ID: intentID, Ref: ref}
	b.Meta.Status = workflowrecord.Confirmed
	b.Meta.Record("confirmed", now)
	return true, nil
}

// Begin claims the only send attempt. The host must persist this transition
// before calling the Mock downstream; an unknown result is never resent.
func (b *Booking) Begin(actor string, now time.Time) (bool, error) {
	if err := b.Meta.Check(actor, b.Meta.Ref); err != nil {
		return false, err
	}
	switch b.Meta.Status {
	case workflowrecord.Unknown, MockBooked:
		return false, nil
	case workflowrecord.Confirmed:
		if !b.hasIntent() || b.Meta.Receipt != nil {
			return false, workflowrecord.ErrState
		}
	default:
		return false, workflowrecord.ErrState
	}
	if err := b.Snapshot.check(now); err != nil {
		return false, err
	}
	b.Meta.Status = workflowrecord.Unknown
	b.Meta.Record("submission_started", now)
	return true, nil
}

// Complete accepts only a matching receipt for a possible send. Expiry is not
// checked here: a valid receipt describes an operation that already happened.
func (b *Booking) Complete(actor string, receipt workflowrecord.Receipt, now time.Time) (bool, error) {
	if err := b.Meta.Check(actor, b.Meta.Ref); err != nil {
		return false, err
	}
	if b.Meta.Status != workflowrecord.Unknown && b.Meta.Status != MockBooked {
		return false, workflowrecord.ErrState
	}
	if !b.hasIntent() || receipt.Intent != *b.Meta.Intent || strings.TrimSpace(receipt.Number) == "" {
		return false, workflowrecord.ErrReceipt
	}
	if b.Meta.Status == MockBooked {
		if b.Meta.Receipt != nil && receipt == *b.Meta.Receipt {
			return false, nil
		}
		return false, workflowrecord.ErrReceipt
	}
	if b.Meta.Receipt != nil {
		return false, workflowrecord.ErrState
	}
	b.Meta.Receipt = &receipt
	b.Meta.Status = MockBooked
	b.Meta.Record(MockBooked, now)
	return true, nil
}

func (b *Booking) hasIntent() bool {
	return b.Meta.Intent != nil && strings.TrimSpace(b.Meta.Intent.ID) != "" && b.Meta.Intent.Ref == b.Meta.Ref
}
