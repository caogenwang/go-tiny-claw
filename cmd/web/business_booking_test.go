package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/travel/hotel"
	wr "github.com/caogenwang/go-tiny-claw/internal/travel/workflowrecord"
)

func bookingFixture(t *testing.T, now time.Time) storage.MockWorkflow {
	t.Helper()
	q := hotel.SearchQuery{City: "北京", Area: "国贸", CheckIn: now.AddDate(0, 0, 3).Format(time.DateOnly), CheckOut: now.AddDate(0, 0, 4).Format(time.DateOnly), Guests: 2, NightlyBudgetFen: 60000}
	offers, err := (webHotelMockSource{func() time.Time { return now }}).Search(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(hotel.BookingSnapshot{Query: q, Offer: offers.Offers[0]})
	data, _ := json.Marshal(bookingOffer(offers.Offers[0]))
	return storage.MockWorkflow{Payload: payload, Source: &storage.BusinessResult{Data: data}}
}

func TestHotelBookingTransitions(t *testing.T) {
	now := time.Now().In(webHotelZone)
	row := bookingFixture(t, now)
	req := storage.MockRequest{Owner: webOwner, RunID: "r_fixture001"}
	var view bookingView
	var ref wr.Ref
	step := func(action string, at time.Time, want error, update bool) json.RawMessage {
		t.Helper()
		req.Action = action
		changed, send, err := view.transition(req, ref, &row, at)
		if !errors.Is(err, want) || changed != update || (len(send) > 0) != (action == "submit" && changed) {
			t.Fatalf("%s changed=%t send=%t error=%v", action, changed, len(send) > 0, err)
		}
		return send
	}
	expired := now.Add(time.Hour)
	step("prepare", expired, wr.ErrPayload, false)
	row = bookingFixture(t, now)
	step("prepare", now, nil, true)
	row.Source = nil
	valid := *view.Ref
	step("submit", now, wr.ErrVersion, false)
	ref = valid
	step("submit", now, wr.ErrState, false)
	step("confirm", expired, wr.ErrPayload, false)
	ref.Version++
	step("confirm", now, wr.ErrVersion, false)
	ref = valid
	step("confirm", now, nil, true)
	intent := row.Intent
	step("confirm", now, nil, false)
	if row.Intent != intent || intent == "" {
		t.Fatal("intent changed")
	}
	step("submit", expired, wr.ErrPayload, false)
	receipt := step("submit", now, nil, true)
	step("submit", now, nil, false)
	step("reconcile", expired, nil, false)
	row.Receipt = []byte(strings.Replace(string(receipt), intent, "different", 1))
	step("reconcile", expired, nil, false)
	if view.Status != wr.Unknown {
		t.Fatal("incorrect reconciliation")
	}
	row.Receipt = receipt
	step("get", expired, nil, false)
	if view.Status != wr.Unknown {
		t.Fatal("GET applied receipt")
	}
	step("reconcile", expired, nil, true)
	step("reconcile", expired, nil, false)
	step("submit", expired, nil, false)
	if view.Status != hotel.MockBooked || view.Number == "" {
		t.Fatal("missing booking")
	}
	req.Owner.TenantID = "different"
	step("get", now, session.ErrCorrupt, false)
	req.Owner = webOwner
	row.Payload = append(row.Payload, ' ')
	step("get", now, session.ErrCorrupt, false)
	row = bookingFixture(t, now)
	row.Source.Data = []byte(`{"mock":true,"total_fen":1}`)
	step("prepare", now, session.ErrCorrupt, false)
	row.Payload = nil
	step("get", now, nil, false)
	if view.Status != "unavailable" {
		t.Fatal("legacy card became bookable")
	}
	step("prepare", now, wr.ErrPayload, false)
}

type bookingHTTPFixture struct {
	row   storage.MockWorkflow
	calls int
}

func (f *bookingHTTPFixture) MockWorkflow(_ context.Context, _ *scheduler.Permit, req storage.MockRequest, step storage.MockTransition) error {
	f.calls++
	if req.Owner != webOwner || req.RunID != "r_fixture001" || req.Capability != "hotel" || req.Kind != "hotel_recommendation" || req.Version != 1 {
		return errors.New("wrong binding")
	}
	changed, _, err := step(&f.row)
	if changed {
		f.row.Source = nil
	}
	return err
}

func TestHotelBookingHTTP(t *testing.T) {
	c := runtimeConfigFixture()
	c.BusinessMock = false
	c.HotelBooking = true
	if c.validate() == nil {
		t.Fatal("booking without Mock enabled")
	}
	p, cookie, _, do := runPlatform(t, &fixtureRuns{})
	p.business = (&businessHTTPFixture{}).service()
	const url = "/api/v1/travel/hotel-bookings/r_fixture001"
	assertAPIError(t, do("GET", url, ""), 503)
	f := &bookingHTTPFixture{row: bookingFixture(t, time.Now().In(webHotelZone))}
	p.business.booking = f
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, platformRequest("POST", url+"/prepare", "{}", cookie, ""))
	assertAPIError(t, rec, 403)
	assertAPIError(t, do("GET", url+"/submit", ""), 405)
	assertAPIError(t, do("GET", url+"?now=1", ""), 400)
	assertAPIError(t, do("POST", url+"/prepare", `{"total_fen":1}`), 400)
	for _, bad := range []string{`{}`, `{"id":"x","id":"y"}`, `{"Version":1}`, `{"intent":"x"}`} {
		assertAPIError(t, do("POST", url+"/confirm", bad), 400)
	}
	if f.calls != 0 {
		t.Fatal("invalid request reached storage")
	}
	post := func(action, body, status string) bookingView {
		t.Helper()
		r := do("POST", url+"/"+action, body)
		var v bookingView
		if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &v) != nil || v.Status != status || v.Guests != 2 || v.Ref == nil {
			t.Fatalf("%s: %d %s", action, r.Code, v.Status)
		}
		for _, key := range []string{"intent", "owner", "offer_id", "capacity", "nightly_budget_fen", "events"} {
			if strings.Contains(r.Body.String(), key) {
				t.Fatal("private field", key)
			}
		}
		return v
	}
	prepared := post("prepare", "{}", wr.AwaitingConfirmation)
	ref, _ := json.Marshal(prepared.Ref)
	assertAPIError(t, do("POST", url+"/submit", string(ref)), 409)
	post("confirm", string(ref), wr.Confirmed)
	post("submit", string(ref), wr.Unknown)
	post("submit", string(ref), wr.Unknown)
	post("reconcile", string(ref), wr.Unknown)
}
