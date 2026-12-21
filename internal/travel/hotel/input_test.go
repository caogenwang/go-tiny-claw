package hotel

import (
	"errors"
	"slices"
	"testing"
	"time"
)

func TestResolveHotelInputAndFollowup(t *testing.T) {
	ref := time.Date(2027, 1, 3, 16, 30, 0, 0, time.UTC).In(time.FixedZone("UTC+08", 8*3600)) // Monday locally.
	r, err := ResolveInput(`{"city":" 北京 ","area":"国贸","check_in":"下周二","check_out":"下周四","nightly_budget":"600.05 元","free_cancel":true}`, ref, SearchQuery{})
	if err != nil || !slices.Equal(r.Missing, []string{"guests"}) || r.Draft.CheckIn != "2027-01-12" || r.Draft.CheckOut != "2027-01-14" || r.Draft.NightlyBudgetFen != 60_005 {
		t.Fatalf("initial resolution = %+v, %v", r, err)
	}
	later, err := ResolveInput(`{"guests":2}`, ref.AddDate(0, 0, 7), r.Draft)
	want := r.Draft
	want.Guests = 2
	if err != nil || len(later.Missing) != 0 || later.Draft != want || !later.Draft.FreeCancel {
		t.Fatalf("followup changed previously normalized dates or budget: %+v, %v", later, err)
	}
	if stale, err := ResolveInput(`{"guests":2}`, ref.AddDate(0, 0, 10), r.Draft); !errors.Is(err, ErrInput) || stale.Draft != (SearchQuery{}) {
		t.Fatalf("expired dates must not produce a query: %+v, %v", stale, err)
	}
}

func TestRejectAmbiguousAndInvalidHotelInput(t *testing.T) {
	_, ref := hotelTestQuery()
	for _, raw := range []string{
		`{"check_in":"下周"}`, `{"check_in":"2027-02-30"}`, `{"check_in":"本周一"}`,
		`{"check_in":"明天","check_out":"明天"}`, `{"nightly_budget":"500-600"}`, `{"nightly_budget":"1.005"}`,
		`{"nightly_budget":"0"}`, `{"guests":0}`, `{"guests":9}`, `{"capability_version":1}`,
	} {
		if got, err := ResolveInput(raw, ref, SearchQuery{}); !errors.Is(err, ErrInput) || got.Draft != (SearchQuery{}) {
			t.Errorf("accepted %s: %+v, %v", raw, got, err)
		}
	}
}
