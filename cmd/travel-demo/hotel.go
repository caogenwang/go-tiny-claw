package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/travel/hotel"
	travelrun "github.com/caogenwang/go-tiny-claw/internal/travel/run"
)

type mockHotelSource struct {
	scenario string
	now      time.Time
	// The read-only demo keeps its historical fixture dates. A durable
	// workflow sets its own synthetic dates relative to the real clock.
	checkIn, checkOut string
}

func (s mockHotelSource) Search(ctx context.Context, q hotel.SearchQuery) (hotel.SearchResult, error) {
	if err := ctx.Err(); err != nil {
		return hotel.SearchResult{}, err
	}
	if s.scenario == "unavailable" {
		return hotel.SearchResult{}, hotel.ErrSearchUnavailable
	}
	checkIn, checkOut := s.checkIn, s.checkOut
	freeUntil := time.Date(2027, 1, 11, 18, 0, 0, 0, s.now.Location())
	if checkIn == "" {
		checkIn, checkOut = "2027-01-12", "2027-01-14"
	} else if date, err := time.ParseInLocation(time.DateOnly, checkIn, s.now.Location()); err == nil {
		freeUntil = date.AddDate(0, 0, -1).Add(18 * time.Hour)
	}
	if q.City != "北京" || (q.Area != "" && q.Area != "国贸") || q.CheckIn != checkIn || q.CheckOut != checkOut {
		return hotel.SearchResult{}, nil // This fixture cannot speak for other searches.
	}
	if s.scenario == "empty" {
		return hotel.SearchResult{Complete: true}, nil
	}
	makeOffer := func(id, name, room string, total int64) hotel.Offer {
		return hotel.Offer{
			ID: id, Hotel: name, Room: room, City: "北京", Area: "国贸",
			CheckIn: q.CheckIn, CheckOut: q.CheckOut, Capacity: 2,
			TotalFen: total, Currency: "CNY", CancelTerms: "入住前一日 18:00（UTC+08:00）前免费取消",
			FreeCancelUntil: freeUntil,
			ExpiresAt:       s.now.Add(time.Hour),
		}
	}
	standard := makeOffer("mock-basic", "模拟国贸南店", "双床房", 98_000)
	if s.scenario == "partial" {
		return hotel.SearchResult{Offers: []hotel.Offer{standard}}, nil
	}
	upgrade := makeOffer("mock-comfort", "模拟国贸北店", "城景双床房", 112_000)
	return hotel.SearchResult{Offers: []hotel.Offer{upgrade, standard}, Complete: true}, nil
}

// hotelScript provides repeatable demo behavior, not general language parsing.
// Only its tool arguments are scripted; the recommendation comes from tool output.
type hotelScript struct {
	query   hotel.SearchQuery
	clarify bool
}

func (s *hotelScript) Generate(ctx context.Context, messages []schema.Message, defs []schema.ToolDefinition) (*schema.Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	const callID = "demo-hotel-search"
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		// Session represents a tool result as a user message with a call ID;
		// the OpenAI adapter translates it to the wire-level tool role.
		if m.Role != schema.RoleUser || m.ToolCallID != callID {
			continue
		}
		if i == 0 || messages[i-1].Role != schema.RoleAssistant || len(messages[i-1].ToolCalls) != 1 ||
			messages[i-1].ToolCalls[0].ID != callID || messages[i-1].ToolCalls[0].Name != hotel.SearchTool {
			return nil, errors.New("工具结果未与请求配对")
		}
		var receipt hotel.SearchReceipt
		if travelrun.DecodeObject(m.Content, &receipt) != nil || !strings.HasPrefix(receipt.Ref, "search_") || receipt.Offers == nil || receipt.Query != s.query {
			return hotelAnswer(hotel.Candidate{Kind: "unavailable"})
		}
		if len(receipt.Offers) == 0 {
			if receipt.Complete {
				return hotelAnswer(hotel.Candidate{Kind: "no_offers", SearchRef: receipt.Ref})
			}
			return hotelAnswer(hotel.Candidate{Kind: "unavailable"})
		}
		best := receipt.Offers[0]
		for _, o := range receipt.Offers[1:] {
			if o.TotalFen < best.TotalFen {
				best = o
			}
		}
		return hotelAnswer(hotel.Candidate{Kind: "recommend", SearchRef: receipt.Ref, OfferID: best.ID})
	}
	if s.clarify {
		return hotelAnswer(hotel.Candidate{Kind: "clarify", Missing: []string{"guests"}})
	}
	if len(defs) != 1 || defs[0].Name != hotel.SearchTool {
		return nil, errors.New("酒店工具未按预期装配")
	}
	args, err := json.Marshal(s.query)
	if err != nil {
		return nil, err
	}
	return &schema.Message{Role: schema.RoleAssistant, ToolCalls: []schema.ToolCall{{ID: callID, Name: hotel.SearchTool, Arguments: args}}}, nil
}

func hotelAnswer(c hotel.Candidate) (*schema.Message, error) {
	body, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	return &schema.Message{Role: schema.RoleAssistant, Content: string(body)}, nil
}
