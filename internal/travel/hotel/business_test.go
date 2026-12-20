package hotel

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
	travelrun "github.com/caogenwang/go-tiny-claw/internal/travel/run"
)

type offerSourceFunc func(context.Context, SearchQuery) (SearchResult, error)

func (f offerSourceFunc) Search(ctx context.Context, q SearchQuery) (SearchResult, error) {
	return f(ctx, q)
}

func TestOnlyKnownReadOnlyHotelToolIsAllowed(t *testing.T) {
	b := Business(nil, time.Now)
	registered := b.Tools(t.TempDir())
	if b.EnableSubagent || len(registered) != 1 || registered[0].Name() != SearchTool || registered[0].Spec().SideEffect ||
		registered[0].Meta().SideEffect != schema.SideEffectRead || registered[0].Meta().Timeout <= 0 {
		t.Fatalf("invalid hotel business registration: %+v", registered)
	}
	for _, tc := range []struct {
		call policy.Call
		want policy.Decision
	}{
		{policy.Call{Tool: SearchTool, Known: true}, policy.Allow},
		{policy.Call{Tool: SearchTool, Known: true, SideEffect: true}, policy.Deny},
		{policy.Call{Tool: SearchTool}, policy.Deny},
		{policy.Call{Tool: "read_file", Known: true}, policy.Deny},
	} {
		if got := b.Policy(t.Context(), tc.call); got.Decision != tc.want {
			t.Errorf("policy(%+v) = %+v, want %v", tc.call, got, tc.want)
		}
	}
}

func hotelTestQuery() (SearchQuery, time.Time) {
	return SearchQuery{City: "北京", Area: "国贸", CheckIn: "2027-01-12", CheckOut: "2027-01-14", Guests: 2, NightlyBudgetFen: 60_000, FreeCancel: true},
		time.Date(2027, 1, 5, 9, 0, 0, 0, time.FixedZone("UTC+08:00", 8*3600))
}

func TestHotelValidateRejectsUnsupportedClaims(t *testing.T) {
	q, now := hotelTestQuery()
	qJSON, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	original := SearchReceipt{Ref: "search_original", Query: q, SearchResult: SearchResult{Complete: true, Offers: []Offer{{
		ID: "original", Hotel: "模拟酒店", Room: "双床房", City: q.City, Area: q.Area,
		CheckIn: q.CheckIn, CheckOut: q.CheckOut, Capacity: 2, TotalFen: 98_000, Currency: "CNY",
		FreeCancelUntil: now.Add(time.Hour), ExpiresAt: now.Add(time.Minute), CancelTerms: "免费取消",
	}}}}
	for _, tc := range []struct {
		name      string
		candidate string
		change    func(*SearchReceipt)
		at        time.Time
		wantErr   error
	}{
		{"forged ID", `{"kind":"recommend","search_ref":"search_original","offer_id":"fake"}`, nil, now, ErrInvalidCandidate},
		{"forged search", `{"kind":"recommend","search_ref":"search_other","offer_id":"original"}`, nil, now, ErrInvalidCandidate},
		{"expired after tool return", `{"kind":"recommend","search_ref":"search_original","offer_id":"original"}`, nil, now.Add(time.Minute), ErrInvalidCandidate},
		{"receipt for another query", `{"kind":"recommend","search_ref":"search_original","offer_id":"original"}`, func(r *SearchReceipt) { r.Query.Guests++ }, now, ErrInvalidCandidate},
		{"model supplied price", `{"kind":"recommend","search_ref":"search_original","offer_id":"original","total_fen":1}`, nil, now, ErrInvalidCandidate},
		{"partial zero is not definitive", `{"kind":"no_offers","search_ref":"search_original"}`, func(r *SearchReceipt) { r.Complete, r.Offers = false, []Offer{} }, now, ErrSearchUnavailable},
		{"nonempty is not no offers", `{"kind":"no_offers","search_ref":"search_original"}`, nil, now, ErrSearchUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := original
			if tc.change != nil {
				tc.change(&r)
			}
			body, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			_, err = Validate(travelrun.Result{Candidate: tc.candidate, Receipts: []travelrun.Receipt{{Name: SearchTool, Arguments: qJSON, Output: string(body)}}}, tc.at)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err=%v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestRegistryRejectsLateSourceSuccess(t *testing.T) {
	q, now := hotelTestQuery()
	args, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	registry := tools.NewRegistry(t.TempDir())
	registry.Register(searchTool{
		source: offerSourceFunc(func(ctx context.Context, _ SearchQuery) (SearchResult, error) {
			<-ctx.Done()
			return SearchResult{Complete: true}, nil // The source reports success after the tool deadline.
		}),
		now: func() time.Time { return now }, timeout: 20 * time.Millisecond,
	})
	r := registry.Execute(t.Context(), schema.ToolCall{ID: "late", Name: SearchTool, Arguments: args})
	if !r.IsError || r.ToolCallID != "late" || r.ErrorKind != errkind.Timeout || json.Valid([]byte(r.Output)) {
		t.Fatalf("late success must not become a successful JSON receipt: %+v", r)
	}
}
