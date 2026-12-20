package hotel

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	travelrun "github.com/caogenwang/go-tiny-claw/internal/travel/run"
	"github.com/caogenwang/go-tiny-claw/internal/travel/workflowrecord"
)

var bookingTestRef = workflowrecord.Ref{ID: "booking-1", Version: 2, Snapshot: "quote-2"}

func validatedBookingOutcome(t *testing.T, freeCancel bool, expiresIn, freeCancelFor time.Duration) (Outcome, time.Time) {
	t.Helper()
	q, now := hotelTestQuery()
	q.FreeCancel = freeCancel
	offer := Offer{
		ID: "original", Hotel: "模拟酒店", Room: "双床房", City: q.City, Area: q.Area,
		CheckIn: q.CheckIn, CheckOut: q.CheckOut, Capacity: 2, TotalFen: 98_000, Currency: "CNY",
		CancelTerms: "截止时间前免费取消", ExpiresAt: now.Add(expiresIn), FreeCancelUntil: now.Add(freeCancelFor),
	}
	query, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(SearchReceipt{Ref: "search_original", Query: q, SearchResult: SearchResult{Offers: []Offer{offer}, Complete: true}})
	if err != nil {
		t.Fatal(err)
	}
	out, err := Validate(travelrun.Result{
		Candidate: `{"kind":"recommend","search_ref":"search_original","offer_id":"original"}`,
		Receipts:  []travelrun.Receipt{{Name: SearchTool, Arguments: query, Output: string(body)}},
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	return out, now
}

func newTestBooking(t *testing.T) (Booking, time.Time) {
	t.Helper()
	out, now := validatedBookingOutcome(t, true, time.Hour, 2*time.Hour)
	b, err := NewBooking("alice", bookingTestRef, out, now)
	if err != nil {
		t.Fatal(err)
	}
	return b, now
}

func TestNewBookingFreezesValidatedRecommendation(t *testing.T) {
	out, now := validatedBookingOutcome(t, true, time.Hour, 2*time.Hour)
	b, err := NewBooking("alice", bookingTestRef, out, now)
	if err != nil {
		t.Fatal(err)
	}
	want := BookingSnapshot{Query: *out.Query, Offer: *out.Offer}
	out.Query.NightlyBudgetFen++
	out.Offer.TotalFen++
	out.Offer.CancelTerms = "已修改"
	p := b.Payload().(BookingSnapshot)
	if p != want {
		t.Fatalf("frozen snapshot = %+v, want %+v", p, want)
	}
	p.Offer.ExpiresAt = now
	if got := b.Payload(); got != want {
		t.Fatalf("payload copy modified snapshot: %+v", got)
	}
	if b.Current() != &b.Meta || b.Meta.Owner != "alice" || b.Meta.Ref != bookingTestRef || b.Meta.Status != workflowrecord.AwaitingConfirmation || b.Meta.Intent != nil || b.Meta.Receipt != nil {
		t.Fatalf("invalid initial metadata: %+v", b.Meta)
	}
	for _, tc := range []struct {
		name   string
		change func(*Outcome)
	}{
		{"not a recommendation", func(o *Outcome) { o.Kind = "no_offers" }},
		{"missing quote", func(o *Outcome) { o.Offer = nil }},
		{"missing query", func(o *Outcome) { o.Query = nil }},
		{"wrong currency", func(o *Outcome) { o.Offer.Currency = "USD" }},
		{"missing cancellation terms", func(o *Outcome) { o.Offer.CancelTerms = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, now := validatedBookingOutcome(t, true, time.Hour, 2*time.Hour)
			tc.change(&out)
			if _, err := NewBooking("alice", bookingTestRef, out, now); !errors.Is(err, workflowrecord.ErrPayload) {
				t.Fatalf("NewBooking error = %v, want ErrPayload", err)
			}
		})
	}
}

func TestBookingChecksOfferAndCancellationBeforeConfirmAndBegin(t *testing.T) {
	for _, tc := range []struct {
		name             string
		freeCancel       bool
		expires, cancels time.Duration
	}{
		{"quote expired", true, time.Minute, time.Hour},
		{"required free cancellation expired", true, time.Hour, time.Minute},
		{"offered free cancellation expired", false, time.Hour, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, now := validatedBookingOutcome(t, tc.freeCancel, tc.expires, tc.cancels)
			deadline := now.Add(time.Minute)
			if _, err := NewBooking("alice", bookingTestRef, out, deadline); !errors.Is(err, workflowrecord.ErrPayload) {
				t.Fatalf("NewBooking at deadline error = %v, want ErrPayload", err)
			}
			b, err := NewBooking("alice", bookingTestRef, out, now)
			if err != nil {
				t.Fatal(err)
			}
			if changed, err := b.Confirm("alice", bookingTestRef, "intent-1", deadline); changed || !errors.Is(err, workflowrecord.ErrPayload) || b.Meta.Intent != nil || len(b.Meta.Events) != 1 {
				t.Fatalf("Confirm at deadline = %v, %v, meta %+v", changed, err, b.Meta)
			}
			if changed, err := b.Confirm("alice", bookingTestRef, "intent-1", now); !changed || err != nil {
				t.Fatalf("Confirm before deadline = %v, %v", changed, err)
			}
			if changed, err := b.Begin("alice", deadline); changed || !errors.Is(err, workflowrecord.ErrPayload) || b.Meta.Status != workflowrecord.Confirmed || len(b.Meta.Events) != 2 {
				t.Fatalf("Begin at deadline = %v, %v, meta %+v", changed, err, b.Meta)
			}
		})
	}
}

func TestBookingConfirmChecksOwnerAndExactReference(t *testing.T) {
	for _, tc := range []struct {
		name, actor string
		ref         workflowrecord.Ref
		wantErr     error
	}{
		{"wrong actor before ref", "bob", workflowrecord.Ref{}, workflowrecord.ErrActor},
		{"wrong instance", "alice", workflowrecord.Ref{ID: "other", Version: 2, Snapshot: "quote-2"}, workflowrecord.ErrVersion},
		{"prior version", "alice", workflowrecord.Ref{ID: "booking-1", Version: 1, Snapshot: "quote-2"}, workflowrecord.ErrVersion},
		{"wrong snapshot", "alice", workflowrecord.Ref{ID: "booking-1", Version: 2, Snapshot: "other"}, workflowrecord.ErrVersion},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, now := newTestBooking(t)
			for _, status := range []string{workflowrecord.AwaitingConfirmation, workflowrecord.Confirmed, workflowrecord.Unknown, MockBooked} {
				b.Meta.Status = status
				if changed, err := b.Confirm(tc.actor, tc.ref, "intent-1", now); changed || !errors.Is(err, tc.wantErr) || len(b.Meta.Events) != 1 {
					t.Fatalf("Confirm in %s = %v, %v; want unchanged, %v", status, changed, err, tc.wantErr)
				}
			}
		})
	}
}

func TestBookingSingleIntentAndMatchingReceipt(t *testing.T) {
	b, now := newTestBooking(t)
	ref := bookingTestRef
	intent := workflowrecord.Intent{ID: "intent-1", Ref: ref}
	receipt := workflowrecord.Receipt{Intent: intent, Number: "mock-hotel-1"}
	assert := func(label string, changed bool, err error, wantChanged bool, wantErr error, status string, events int) {
		t.Helper()
		if changed != wantChanged || !errors.Is(err, wantErr) || b.Meta.Status != status || len(b.Meta.Events) != events {
			t.Fatalf("%s = %v, %v; meta %+v; want %v, %v, %s, %d events", label, changed, err, b.Meta, wantChanged, wantErr, status, events)
		}
	}
	changed, err := b.Begin("alice", now)
	assert("begin before confirm", changed, err, false, workflowrecord.ErrState, workflowrecord.AwaitingConfirmation, 1)
	changed, err = b.Confirm("alice", ref, "", now)
	assert("confirm without intent ID", changed, err, false, workflowrecord.ErrState, workflowrecord.AwaitingConfirmation, 1)
	changed, err = b.Confirm("alice", ref, intent.ID, now)
	assert("confirm", changed, err, true, nil, workflowrecord.Confirmed, 2)
	changed, err = b.Confirm("alice", ref, "new-id", now)
	assert("repeat confirm", changed, err, false, nil, workflowrecord.Confirmed, 2)
	changed, err = b.Complete("alice", receipt, now)
	assert("complete before begin", changed, err, false, workflowrecord.ErrState, workflowrecord.Confirmed, 2)
	changed, err = b.Begin("bob", now)
	assert("begin after actor change", changed, err, false, workflowrecord.ErrActor, workflowrecord.Confirmed, 2)
	changed, err = b.Begin("alice", now)
	assert("begin", changed, err, true, nil, workflowrecord.Unknown, 3)

	// Simulate reloading the possible-send marker, then reconciling after expiry.
	body, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	b = Booking{}
	if err := json.Unmarshal(body, &b); err != nil {
		t.Fatal(err)
	}
	later := now.Add(3 * time.Hour)
	changed, err = b.Confirm("alice", ref, "another-id", later)
	assert("repeat confirm while unknown", changed, err, false, nil, workflowrecord.Unknown, 3)
	changed, err = b.Begin("alice", later)
	assert("repeat begin while unknown", changed, err, false, nil, workflowrecord.Unknown, 3)
	changed, err = b.Complete("bob", receipt, later)
	assert("complete with wrong actor", changed, err, false, workflowrecord.ErrActor, workflowrecord.Unknown, 3)
	for _, bad := range []workflowrecord.Receipt{
		{Intent: workflowrecord.Intent{ID: "other", Ref: ref}, Number: receipt.Number},
		{Intent: workflowrecord.Intent{ID: intent.ID, Ref: workflowrecord.Ref{ID: ref.ID, Version: 1, Snapshot: ref.Snapshot}}, Number: receipt.Number},
		{Intent: intent, Number: " "},
	} {
		changed, err = b.Complete("alice", bad, later)
		assert("complete with mismatched receipt", changed, err, false, workflowrecord.ErrReceipt, workflowrecord.Unknown, 3)
	}
	changed, err = b.Complete("alice", receipt, later)
	assert("complete after expiry", changed, err, true, nil, MockBooked, 4)
	changed, err = b.Complete("alice", receipt, later)
	assert("repeat complete", changed, err, false, nil, MockBooked, 4)
	changed, err = b.Complete("alice", workflowrecord.Receipt{Intent: intent, Number: "other"}, later)
	assert("replace recorded receipt", changed, err, false, workflowrecord.ErrReceipt, MockBooked, 4)
	changed, err = b.Confirm("alice", ref, "another-id", later)
	assert("repeat confirm after success", changed, err, false, nil, MockBooked, 4)
	changed, err = b.Begin("alice", later)
	assert("repeat begin after success", changed, err, false, nil, MockBooked, 4)
	if *b.Meta.Intent != intent || *b.Meta.Receipt != receipt {
		t.Fatalf("immutable intent or receipt was replaced: %+v", b.Meta)
	}
	wantEvents := []workflowrecord.Audit{
		{Action: "prepared", At: now.UTC(), Ref: ref}, {Action: "confirmed", At: now.UTC(), Ref: ref},
		{Action: "submission_started", At: now.UTC(), Ref: ref}, {Action: MockBooked, At: later.UTC(), Ref: ref},
	}
	if !reflect.DeepEqual(b.Meta.Events, wantEvents) {
		t.Fatalf("audit = %+v, want %+v", b.Meta.Events, wantEvents)
	}
}
