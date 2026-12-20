// Package hotel provides a read-only hotel recommendation business.
package hotel

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

const SearchTool = "search_hotel_offers"

// The first demo supports CNY prices only. The budget is an average per night,
// compared against the tax-inclusive total in integer fen.
type SearchQuery struct {
	City             string `json:"city"`
	Area             string `json:"area"`
	CheckIn          string `json:"check_in"`
	CheckOut         string `json:"check_out"`
	Guests           int    `json:"guests"`
	NightlyBudgetFen int64  `json:"nightly_budget_fen"`
	FreeCancel       bool   `json:"free_cancel"`
}

type Offer struct {
	ID              string    `json:"offer_id"`
	Hotel           string    `json:"hotel"`
	Room            string    `json:"room"`
	City            string    `json:"city"`
	Area            string    `json:"area"`
	CheckIn         string    `json:"check_in"`
	CheckOut        string    `json:"check_out"`
	Capacity        int       `json:"capacity"`
	TotalFen        int64     `json:"total_fen"`
	Currency        string    `json:"currency"`
	FreeCancelUntil time.Time `json:"free_cancel_until,omitempty"`
	CancelTerms     string    `json:"cancel_terms"`
	ExpiresAt       time.Time `json:"expires_at"`
}

// Complete indicates whether the source exhausted its search. Partial results
// can support a recommendation but never a definitive "no offers" outcome.
type SearchResult struct {
	Offers   []Offer `json:"offers"`
	Complete bool    `json:"complete"`
}

type OfferSource interface {
	Search(context.Context, SearchQuery) (SearchResult, error)
}

type SearchReceipt struct {
	Ref   string      `json:"search_ref"`
	Query SearchQuery `json:"query"`
	SearchResult
}

type Candidate struct {
	Kind      string   `json:"kind"`
	SearchRef string   `json:"search_ref,omitempty"`
	OfferID   string   `json:"offer_id,omitempty"`
	Missing   []string `json:"missing,omitempty"`
}

type Outcome struct {
	Kind    string       `json:"kind"`
	Query   *SearchQuery `json:"query,omitempty"`
	Offer   *Offer       `json:"offer,omitempty"`
	Missing []string     `json:"missing,omitempty"`
	Partial bool         `json:"partial,omitempty"`
}

var (
	ErrInvalidCandidate  = errors.New("酒店候选结果不可信")
	ErrSearchUnavailable = errors.New("未取得完整且可用的酒店查询结果")
)

func textOK(s string, max int) bool {
	return s != "" && len(s) <= max && strings.TrimSpace(s) == s
}

func (q SearchQuery) nights() (int64, error) {
	in, errIn := time.Parse(time.DateOnly, q.CheckIn)
	out, errOut := time.Parse(time.DateOnly, q.CheckOut)
	if errIn != nil || errOut != nil || !out.After(in) || out.After(in.AddDate(0, 0, 30)) {
		return 0, errors.New("入住和离店应为绝对日期，间隔 1 至 30 晚")
	}
	return int64(out.Sub(in) / (24 * time.Hour)), nil
}

func (q SearchQuery) validate(now time.Time) error {
	if !textOK(q.City, 120) || len(q.Area) > 120 || strings.TrimSpace(q.Area) != q.Area || q.Guests < 1 || q.Guests > 8 || q.NightlyBudgetFen <= 0 || q.NightlyBudgetFen > 10_000_000 {
		return errors.New("请提供有效城市、人数和每晚预算；商圈可留空")
	}
	if _, err := q.nights(); err != nil {
		return err
	}
	if q.CheckIn < now.Format(time.DateOnly) {
		return errors.New("入住日期不能早于基准日期")
	}
	return nil
}

func (o Offer) matches(q SearchQuery, now time.Time) bool {
	nights, err := q.nights()
	return err == nil && textOK(o.ID, 100) && textOK(o.Hotel, 160) && textOK(o.Room, 120) && textOK(o.CancelTerms, 320) &&
		o.City == q.City && (q.Area == "" || o.Area == q.Area) && o.CheckIn == q.CheckIn && o.CheckOut == q.CheckOut &&
		o.Capacity >= q.Guests && o.Currency == "CNY" && o.TotalFen > 0 && o.TotalFen <= nights*q.NightlyBudgetFen &&
		o.ExpiresAt.After(now) && (!q.FreeCancel || o.FreeCancelUntil.After(now))
}

func invalidCandidate(reason string) error {
	return fmt.Errorf("%w: %s", ErrInvalidCandidate, reason)
}
