package hotel

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	travelrun "github.com/caogenwang/go-tiny-claw/internal/travel/run"
)

type boundScript func([]schema.Message, []schema.ToolDefinition) (*schema.Message, error)

func (f boundScript) Generate(_ context.Context, m []schema.Message, d []schema.ToolDefinition) (*schema.Message, error) {
	return f(m, d)
}

func TestBoundHotelUsesHostQueryAndActualHarnessReceipt(t *testing.T) {
	q, now := hotelTestQuery()
	clock := func() time.Time { return now }
	calls := 0
	b, err := BoundBusiness(offerSourceFunc(func(_ context.Context, got SearchQuery) (SearchResult, error) {
		calls++
		if got != q {
			t.Errorf("source received %+v, want binding %+v", got, q)
		}
		return SearchResult{Complete: true, Offers: []Offer{{
			ID: "mock-room", Hotel: "模拟酒店", Room: "双床房", City: q.City, Area: q.Area,
			CheckIn: q.CheckIn, CheckOut: q.CheckOut, TotalFen: 98_000, Currency: "CNY", Capacity: 2,
			FreeCancelUntil: now.Add(time.Hour), ExpiresAt: now.Add(time.Minute), CancelTerms: "免费取消",
		}}}, nil
	}), clock, q)
	if err != nil {
		t.Fatal(err)
	}
	tool := b.Tools(t.TempDir())[0]
	for _, args := range []json.RawMessage{nil, json.RawMessage(`null`), json.RawMessage(`[]`), json.RawMessage(`{} {}`), json.RawMessage(`{"city":"上海"}`)} {
		if b.Policy(t.Context(), policy.Call{Tool: SearchTool, Known: true, Arguments: args}).Decision != policy.Deny {
			t.Errorf("policy accepted %s", args)
		}
		if _, err := tool.Execute(t.Context(), args); err == nil {
			t.Errorf("tool accepted %s", args)
		}
	}
	if calls != 0 {
		t.Fatalf("invalid arguments reached source %d times", calls)
	}
	p := boundScript(func(messages []schema.Message, defs []schema.ToolDefinition) (*schema.Message, error) {
		if len(defs) != 1 || defs[0].Name != SearchTool {
			return nil, errors.New("unexpected tool definitions")
		}
		const callID = "bound-search"
		for i := len(messages) - 1; i >= 0; i-- {
			m := messages[i]
			if m.Role != schema.RoleUser || m.ToolCallID != callID {
				continue
			}
			var receipt SearchReceipt
			if err := json.Unmarshal([]byte(m.Content), &receipt); err != nil {
				return nil, err
			}
			body, err := json.Marshal(Candidate{Kind: "recommend", SearchRef: receipt.Ref, OfferID: "mock-room"})
			return &schema.Message{Role: schema.RoleAssistant, Content: string(body)}, err
		}
		return &schema.Message{Role: schema.RoleAssistant, ToolCalls: []schema.ToolCall{{ID: callID, Name: SearchTool, Arguments: json.RawMessage(`{}`)}}}, nil
	})
	r, err := travelrun.Execute(t.Context(), b, p, "scripted", "按宿主绑定执行只读查询", "kind")
	if err != nil || len(r.Receipts) != 1 || calls != 1 {
		t.Fatalf("want one actual tool receipt and source call: receipts=%d calls=%d err=%v", len(r.Receipts), calls, err)
	}
	got, err := ValidateBound(r, now, q)
	if err != nil || got.Query == nil || *got.Query != q || got.Offer == nil || got.Offer.TotalFen != 98_000 {
		t.Fatalf("invalid outcome %+v: %v", got, err)
	}
	if _, err = Validate(r, now); !errors.Is(err, ErrInvalidCandidate) {
		t.Fatalf("legacy validator must still require query arguments: %v", err)
	}
	if _, err = ValidateBound(r, now.Add(time.Minute), q); !errors.Is(err, ErrInvalidCandidate) {
		t.Fatalf("expired quote accepted: %v", err)
	}
	wrong := q
	wrong.Guests++
	if _, err = ValidateBound(r, now, wrong); !errors.Is(err, ErrInvalidCandidate) {
		t.Fatalf("receipt for another binding accepted: %v", err)
	}
}

func TestBoundHotelOnlyCompleteEmptyMaySayNoOffers(t *testing.T) {
	q, now := hotelTestQuery()
	for _, complete := range []bool{false, true} {
		body, err := json.Marshal(SearchReceipt{Ref: "search_fixed", Query: q, SearchResult: SearchResult{Complete: complete, Offers: []Offer{}}})
		if err != nil {
			t.Fatal(err)
		}
		result := travelrun.Result{Candidate: `{"kind":"no_offers","search_ref":"search_fixed"}`, Receipts: []travelrun.Receipt{{Name: SearchTool, Arguments: json.RawMessage(`{ }`), Output: string(body)}}}
		got, err := ValidateBound(result, now, q)
		if complete {
			if err != nil || got.Kind != "no_offers" || got.Offer != nil {
				t.Fatalf("complete empty result not recognized: %+v, %v", got, err)
			}
		} else if !errors.Is(err, ErrSearchUnavailable) {
			t.Fatalf("partial empty result accepted: %+v, %v", got, err)
		}
	}
}
