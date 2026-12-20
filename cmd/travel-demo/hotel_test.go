package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/travel/hotel"
	travelrun "github.com/caogenwang/go-tiny-claw/internal/travel/run"
)

type hotelSourceFunc func(context.Context, hotel.SearchQuery) (hotel.SearchResult, error)

func (f hotelSourceFunc) Search(ctx context.Context, q hotel.SearchQuery) (hotel.SearchResult, error) {
	return f(ctx, q)
}

type scriptFunc func(context.Context, []schema.Message, []schema.ToolDefinition) (*schema.Message, error)

func (f scriptFunc) Generate(ctx context.Context, m []schema.Message, defs []schema.ToolDefinition) (*schema.Message, error) {
	return f(ctx, m, defs)
}

func fixture() (hotel.SearchQuery, time.Time) {
	return hotel.SearchQuery{City: "北京", Area: "国贸", CheckIn: "2027-01-12", CheckOut: "2027-01-14", Guests: 2, NightlyBudgetFen: 60_000, FreeCancel: true},
		time.Date(2027, 1, 5, 9, 0, 0, 0, time.FixedZone("UTC+08:00", 8*3600))
}

func TestHotelReadsActualHarnessReceipts(t *testing.T) {
	q, now := fixture()
	for _, tc := range []struct {
		name, wantID string
		price        int64
	}{
		{"original", "mock-basic", 98_000},
		{"replace-offers", "replacement", 85_300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			source := hotelSourceFunc(func(ctx context.Context, got hotel.SearchQuery) (hotel.SearchResult, error) {
				calls++
				if got != q {
					return hotel.SearchResult{}, errors.New("wrong query")
				}
				set, err := (mockHotelSource{scenario: "recommend", now: now}).Search(ctx, got)
				if tc.name == "replace-offers" {
					set.Offers[0].ID, set.Offers[0].TotalFen = tc.wantID, tc.price
				}
				return set, err
			})
			p := &hotelScript{query: q}
			res, err := travelrun.Execute(t.Context(), hotel.Business(source, func() time.Time { return now }), p, "scripted", demoPrompt, "kind")
			if err != nil || len(res.Receipts) != 1 || calls != 1 {
				t.Fatalf("result=%+v source calls=%d err=%v", res, calls, err)
			}
			got, err := hotel.Validate(res, now)
			if err != nil || got.Offer == nil || got.Offer.ID != tc.wantID || got.Offer.TotalFen != tc.price {
				t.Fatalf("outcome=%+v err=%v", got, err)
			}
		})
	}
}

func TestMockHotelSourceDoesNotClaimUnsupportedSearchIsEmpty(t *testing.T) {
	q, now := fixture()
	q.City = "上海"
	for _, scenario := range []string{"recommend", "empty", "partial"} {
		got, err := (mockHotelSource{scenario: scenario, now: now}).Search(t.Context(), q)
		if err != nil || got.Complete || len(got.Offers) != 0 {
			t.Errorf("%s: search outside fixtures = %+v, %v", scenario, got, err)
		}
	}
}

func TestHotelCLIScenarios(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		partial    bool
		wantErr    error
	}{
		{"recommend", "recommend", false, nil},
		{"clarify", "clarify", false, nil},
		{"empty", "no_offers", false, nil},
		{"partial", "recommend", true, nil},
		{"unavailable", "", false, hotel.ErrSearchUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := execute(t.Context(), []string{"-flow", "hotel", "-scenario", tc.name}, &stdout, &stderr)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) || stdout.Len() != 0 {
					t.Fatalf("stdout=%q err=%v", stdout.String(), err)
				}
				return
			}
			var got struct {
				Mock bool `json:"mock"`
				hotel.Outcome
			}
			if err != nil || json.Unmarshal(stdout.Bytes(), &got) != nil || !got.Mock || got.Kind != tc.kind || got.Partial != tc.partial {
				t.Fatalf("stdout=%q stderr=%q err=%v", stdout.String(), stderr.String(), err)
			}
			if got.Kind == "recommend" && (got.Offer == nil || got.Offer.TotalFen != 98_000 || got.Offer.CancelTerms == "") {
				t.Fatalf("missing validated offer: %s", stdout.String())
			}
		})
	}
}

func TestInvalidOrUnregisteredToolDoesNotReachSource(t *testing.T) {
	q, now := fixture()
	source := hotelSourceFunc(func(context.Context, hotel.SearchQuery) (hotel.SearchResult, error) {
		t.Error("source called for missing or forbidden arguments")
		return hotel.SearchResult{}, errors.New("unexpected query")
	})
	for _, script := range []struct{ name, args string }{
		{hotel.SearchTool, `{"city":"北京","check_in":"2027-01-12","check_out":"2027-01-14","nightly_budget_fen":60000}`},
		{"bash", `{}`},
		{"get_expense_materials", `{}`},
	} {
		t.Run(script.name, func(t *testing.T) {
			calls := 0
			p := scriptFunc(func(_ context.Context, messages []schema.Message, defs []schema.ToolDefinition) (*schema.Message, error) {
				calls++
				if len(defs) != 1 || defs[0].Name != hotel.SearchTool {
					return nil, errors.New("unexpected tool catalog")
				}
				if calls == 1 {
					return &schema.Message{Role: schema.RoleAssistant, ToolCalls: []schema.ToolCall{{ID: "invalid", Name: script.name, Arguments: []byte(script.args)}}}, nil
				}
				if messages[len(messages)-1].ToolCallID != "invalid" {
					return nil, errors.New("missing rejection receipt")
				}
				return hotelAnswer(hotel.Candidate{Kind: "clarify", Missing: []string{"guests"}})
			})
			res, err := travelrun.Execute(t.Context(), hotel.Business(source, func() time.Time { return now }), p, "scripted", clarifyPrompt, "kind")
			if err != nil || calls != 2 || len(res.Receipts) != 0 {
				t.Fatalf("result=%+v calls=%d err=%v", res, calls, err)
			}
		})
	}
	t.Run("clarifies without asking for a tool", func(t *testing.T) {
		p := &hotelScript{query: q, clarify: true}
		res, err := travelrun.Execute(t.Context(), hotel.Business(source, func() time.Time { return now }), p, "scripted", clarifyPrompt, "kind")
		if err != nil || len(res.Receipts) != 0 || !strings.Contains(res.Candidate, "guests") {
			t.Fatalf("result=%+v err=%v", res, err)
		}
	})
}

func TestHotelVerificationUsesCommittedAction(t *testing.T) {
	q, now := fixture()
	for _, repair := range []bool{true, false} {
		name := "exhausted"
		if repair {
			name = "repaired"
		}
		t.Run(name, func(t *testing.T) {
			calls := 0
			p := &hotelScript{query: q}
			wrapped := scriptFunc(func(ctx context.Context, messages []schema.Message, defs []schema.ToolDefinition) (*schema.Message, error) {
				calls++
				if calls == 3 && len(defs) != 0 {
					return nil, errors.New("repair still has tools")
				}
				m, err := p.Generate(ctx, messages, defs)
				if err != nil {
					return nil, err
				}
				switch {
				case calls == 1:
					m.Content = `{"kind":"clarify","missing":["city"]}`
				case calls == 2 || !repair:
					m.Content = `not json`
				}
				return m, nil
			})
			res, err := travelrun.Execute(t.Context(), hotel.Business(mockHotelSource{scenario: "recommend", now: now}, func() time.Time { return now }), wrapped, "scripted", demoPrompt, "kind")
			if calls != 3 {
				t.Fatalf("model calls=%d err=%v", calls, err)
			}
			if !repair {
				if err == nil || res.Candidate != "" {
					t.Fatalf("unexpected publication: %+v, %v", res, err)
				}
				return
			}
			got, validateErr := hotel.Validate(res, now)
			if err != nil || validateErr != nil || got.Kind != "recommend" || got.Offer == nil {
				t.Fatalf("result=%+v outcome=%+v errors=%v / %v", res, got, err, validateErr)
			}
		})
	}
}
