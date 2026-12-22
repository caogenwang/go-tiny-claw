package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/travel/hotel"
	wr "github.com/caogenwang/go-tiny-claw/internal/travel/workflowrecord"
)

type webMockStore interface {
	MockWorkflow(context.Context, *scheduler.Permit, storage.MockRequest, storage.MockTransition) error
}

type bookingView struct {
	RunID  string                  `json:"run_id"`
	Status string                  `json:"status"`
	Ref    *wr.Ref                 `json:"ref,omitempty"`
	Offer  *webHotelRecommendation `json:"offer,omitempty"`
	Guests int                     `json:"guests,omitempty"`
	Number string                  `json:"number,omitempty"`
}

func (p *webPlatform) bookingEnabled() bool {
	return p.business != nil && p.business.enabled && p.business.booking != nil
}

func (p *webPlatform) submissionEnabled() bool {
	return p.business != nil && p.business.enabled && p.business.submission != nil
}

var submissionID = regexp.MustCompile(`^ex_[A-Za-z0-9_-]{43}$`)
var bookingID = regexp.MustCompile(`^bk_[A-Za-z0-9_-]{43}$`)
var bookingDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)
var bookingNumber = regexp.MustCompile(`^MOCK-[A-Za-z0-9_-]{16}$`)

func (p *webPlatform) mockWorkflow(w http.ResponseWriter, r *http.Request, owner auth.Principal, path []string, submission bool) {
	action, method := "get", http.MethodGet
	if len(path) != 1 {
		if len(path) != 2 || (path[1] != "prepare" && path[1] != "confirm" && path[1] != "submit" && path[1] != "reconcile") {
			writeRunError(w, workspace.ErrNotFound)
			return
		}
		action, method = path[1], http.MethodPost
	}
	if !requireMethod(w, r, method) || !validatePlatformQuery(w, r, "", false, false, false) {
		return
	}
	if (submission && !p.submissionEnabled()) || (!submission && !p.bookingEnabled()) {
		unavailable(w)
		return
	}
	if !workspace.ValidRunID(path[0]) {
		writeAPIError(w, 400, "invalid_request", "任务 ID 无效", nil)
		return
	}
	idPattern, store := bookingID, p.business.booking
	req := storage.MockRequest{Owner: owner, RunID: path[0], Action: action, Capability: webHotelCapability, Version: webHotelVersion, Kind: "hotel_recommendation"}
	if submission {
		idPattern, store = submissionID, p.business.submission
		req.Capability, req.Version, req.Kind, req.RequiresSelection = expenseCapability, expenseVersion, "expense_precheck", true
	}
	var ref wr.Ref
	switch action {
	case "get":
		if r.ContentLength != 0 || len(r.TransferEncoding) > 0 {
			writeAPIError(w, 400, "invalid_request", "查询不接受请求体", nil)
			return
		}
	case "prepare":
		if !decodeBody(w, r, &struct{}{}, false) {
			return
		}
	default:
		if !decodeBody(w, r, &ref, false, "id", "version", "snapshot") {
			return
		}
		if !idPattern.MatchString(ref.ID) || ref.Version == 0 || !bookingDigest.MatchString(ref.Snapshot) {
			writeAPIError(w, 400, "invalid_request", "业务引用无效", nil)
			return
		}
	}
	var view any
	err := store.MockWorkflow(r.Context(), p.business.permit, req, func(row *storage.MockWorkflow) (bool, json.RawMessage, error) {
		if submission {
			v := &submissionView{}
			view = v
			return v.transition(r.Context(), req, ref, row, time.Now().UTC())
		}
		v := &bookingView{}
		view = v
		return v.transition(req, ref, row, time.Now().In(webHotelZone))
	})
	p.business.observe(err)
	switch {
	case err == nil:
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(view)
	case errors.Is(err, wr.ErrPayload), errors.Is(err, wr.ErrVersion), errors.Is(err, wr.ErrState), errors.Is(err, storage.ErrIdempotencyConflict):
		if submission {
			writeAPIError(w, 409, "submission_conflict", "报销材料已提交、依据不符或当前状态不允许此操作", nil)
			return
		}
		writeAPIError(w, 409, "booking_conflict", "报价已失效、快照不匹配或当前状态不允许此操作", nil)
	case errors.Is(err, workspace.ErrNotFound), errors.Is(err, storage.ErrQuota), errors.Is(err, session.ErrCorrupt):
		writeRunError(w, err)
	default:
		writeAPIError(w, 503, "service_unavailable", "操作结果未确认，请先查询状态，不要重复提交", nil)
	}
}

func bookingRef(runID, id string, payload []byte) wr.Ref {
	return wr.Ref{ID: id, Version: 1, Snapshot: fmt.Sprintf("%x", sha256.Sum256([]byte(runID+"\x00"+id+"\x00"+string(payload))))}
}

func (v *bookingView) transition(req storage.MockRequest, ref wr.Ref, row *storage.MockWorkflow, now time.Time) (bool, json.RawMessage, error) {
	actor := req.Owner.TenantID + ":" + req.Owner.UserID
	*v = bookingView{RunID: req.RunID, Status: "unavailable"}
	var b hotel.Booking
	var changed bool
	var send json.RawMessage
	var err error
	if len(row.Payload) == 0 && row.Source != nil && req.Action == "get" {
		return false, nil, nil
	}
	if json.Unmarshal(row.Payload, &b.Snapshot) != nil {
		return false, nil, wr.ErrPayload
	}
	q, o := b.Snapshot.Query, b.Snapshot.Offer
	offer := bookingOffer(o)
	if row.Source != nil {
		var public webHotelRecommendation
		if json.Unmarshal(row.Source.Data, &public) != nil {
			return false, nil, session.ErrCorrupt
		}
		public.Partial = false
		public.ExpiresAt = public.ExpiresAt.UTC()
		if public.FreeCancelUntil != nil {
			*public.FreeCancelUntil = public.FreeCancelUntil.UTC()
		}
		expected, _ := json.Marshal(offer)
		actual, _ := json.Marshal(public)
		if string(expected) != string(actual) {
			return false, nil, session.ErrCorrupt
		}
		if req.Action == "get" {
			v.Status = "not_prepared"
			return false, nil, nil
		}
		if req.Action != "prepare" {
			return false, nil, wr.ErrState
		}
		token, e := auth.RandomToken()
		if e != nil {
			return false, nil, e
		}
		row.ID = "bk_" + token
		b, err = hotel.NewBooking(actor, bookingRef(req.RunID, row.ID, row.Payload), hotel.Outcome{Kind: "recommend", Query: &q, Offer: &o}, now)
		changed = true
	} else {
		changed, send, err = advanceMock(&b, hotel.MockBooked, actor, req.Action, ref, bookingRef(req.RunID, row.ID, row.Payload), row, now)
	}
	if err != nil {
		return false, nil, err
	}
	if changed {
		err = saveMockMeta(row, &b.Meta)
	}
	v.Status, v.Ref, v.Offer, v.Guests = b.Meta.Status, &b.Meta.Ref, &offer, q.Guests
	if b.Meta.Receipt != nil {
		v.Number = b.Meta.Receipt.Number
	}
	return changed, send, err
}

type mockState interface {
	Current() *wr.Meta
	Confirm(string, wr.Ref, string, time.Time) (bool, error)
	Begin(string, time.Time) (bool, error)
	Complete(string, wr.Receipt, time.Time) (bool, error)
}

func saveMockMeta(row *storage.MockWorkflow, m *wr.Meta) error {
	row.Status = m.Status
	if m.Intent != nil {
		row.Intent = m.Intent.ID
	}
	var err error
	row.Metadata, err = json.Marshal(m)
	return err
}

// Both adapters validate their own frozen evidence before calling this helper.
// Only Begin may issue a receipt; GET never applies one.
func advanceMock(state mockState, terminal, actor, action string, ref, frozen wr.Ref, row *storage.MockWorkflow, now time.Time) (bool, json.RawMessage, error) {
	m := state.Current()
	if json.Unmarshal(row.Metadata, m) != nil || m.Check(actor, frozen) != nil || m.Status != row.Status ||
		(m.Intent == nil) != (row.Intent == "") || (m.Intent != nil && (m.Intent.ID != row.Intent || m.Intent.Ref != m.Ref)) ||
		(m.Receipt != nil) != (m.Status == terminal) || (m.Receipt != nil && (m.Intent == nil || m.Receipt.Intent != *m.Intent || !bookingNumber.MatchString(m.Receipt.Number))) {
		return false, nil, session.ErrCorrupt
	}
	if action != "get" && action != "prepare" && m.Check(actor, ref) != nil {
		return false, nil, wr.ErrVersion
	}
	switch {
	case action == "reconcile" || (action == "submit" && len(row.Receipt) > 0):
		if m.Status != wr.Unknown && m.Status != terminal {
			return false, nil, wr.ErrState
		}
		var receipt wr.Receipt
		if json.Unmarshal(row.Receipt, &receipt) == nil && bookingNumber.MatchString(receipt.Number) && m.Intent != nil && receipt.Intent == *m.Intent {
			changed, err := state.Complete(actor, receipt, now)
			return changed, nil, err
		}
	case action == "confirm":
		token, err := auth.RandomToken()
		if err != nil {
			return false, nil, err
		}
		changed, err := state.Confirm(actor, ref, token, now)
		return changed, nil, err
	case action == "submit":
		changed, err := state.Begin(actor, now)
		if err != nil || !changed {
			return false, nil, err
		}
		token, err := auth.RandomToken()
		if err != nil {
			return false, nil, err
		}
		send, err := json.Marshal(wr.Receipt{Intent: *m.Intent, Number: "MOCK-" + token[:16]})
		return true, send, err
	}
	return false, nil, nil
}

func bookingOffer(o hotel.Offer) webHotelRecommendation {
	o.ExpiresAt = o.ExpiresAt.UTC()
	o.FreeCancelUntil = o.FreeCancelUntil.UTC()
	dto := webHotelRecommendation{Mock: true, Hotel: o.Hotel, Room: o.Room, City: o.City, Area: o.Area, CheckIn: o.CheckIn, CheckOut: o.CheckOut, TotalFen: o.TotalFen, Currency: o.Currency, CancelTerms: o.CancelTerms, ExpiresAt: o.ExpiresAt}
	if !o.FreeCancelUntil.IsZero() {
		dto.FreeCancelUntil = &o.FreeCancelUntil
	}
	return dto
}
