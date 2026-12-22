package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
)

// Implemented by the authoritative PostgreSQL adapter in step 4. Authorization
// must query owner-bound records; nil is unavailable, never an implicit admin.
type resourceOwners interface {
	AuthorizeSession(context.Context, auth.Principal, string) error
	AuthorizeRun(context.Context, auth.Principal, string) error
}

type webPlatform struct {
	lifecycle  *webRuntime
	auth       auth.Verifier
	owners     resourceOwners
	history    *historyReader
	streams    *sessionStreams
	outputs    *runOutputs
	runs       runService     // nil keeps submit/get/cancel behind the 503 gate.
	sessions   sessionService // nil keeps createSession behind the 503 gate.
	workspaces *workspace.Manager
	business   *webBusinessService
	catalog    *workspace.Catalog
	// Explicit local adapter only; maps server-issued random login tokens to
	// server-configured claims. Client-supplied tenant/user claims are not accepted.
	local      *auth.Manager
	localLogin func(string) (auth.Principal, bool)
}

func (p *webPlatform) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if p.lifecycle != nil {
		if !p.lifecycle.BeginHTTP() {
			unavailable(w)
			return
		}
		defer p.lifecycle.EndHTTP()
	}
	if servePlatformAsset(w, r) {
		return
	}
	if r.URL.Path == "/auth/local/login" {
		p.handleLocalLogin(w, r)
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/api/v1/") && r.URL.Path != "/auth/session" && r.URL.Path != "/auth/logout" {
		// All four legacy APIs are closed in the executable. Legacy test helpers
		// remain unreachable here and cannot leak shared history or subscriptions.
		writeAPIError(w, 404, "not_found", "资源不存在", nil)
		return
	}
	if p.auth == nil {
		writeAPIError(w, 401, "unauthenticated", "请先登录", nil)
		return
	}
	identity, err := p.auth.Authenticate(r)
	if err != nil || !identity.Principal.Valid() || len(identity.CSRFToken) < 16 || len(identity.CSRFToken) > 256 || !time.Now().Before(identity.ExpiresAt) {
		writeAPIError(w, 401, "unauthenticated", "请先登录", nil)
		return
	}
	if r.Method == http.MethodPost || r.Method == http.MethodDelete {
		if err := p.auth.CheckMutation(r, identity); err != nil {
			writeAPIError(w, 403, "csrf_rejected", "请求来源或会话校验失败", nil)
			return
		}
	}
	if r.URL.Path == "/auth/session" {
		if !requireMethod(w, r, http.MethodGet) {
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		json.NewEncoder(w).Encode(struct {
			CSRF              string `json:"csrf_token"`
			BusinessAuto      bool   `json:"business_auto,omitempty"`
			HotelBooking      bool   `json:"hotel_booking,omitempty"`
			ExpenseSubmission bool   `json:"expense_submission,omitempty"`
		}{identity.CSRFToken, p.business != nil && p.business.enabled, p.bookingEnabled(), p.submissionEnabled()})
		return
	}
	if r.URL.Path == "/auth/logout" {
		if !requireMethod(w, r, http.MethodPost) {
			return
		}
		var body struct{}
		if !decodeBody(w, r, &body, true) {
			return
		}
		if p.local == nil {
			unavailable(w)
			return
		}
		p.local.Revoke(r)
		http.SetCookie(w, p.local.ExpiredCookie())
		w.WriteHeader(http.StatusNoContent)
		return
	}
	path := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/"), "/")
	if len(path) >= 3 && path[0] == "travel" && (path[1] == "hotel-bookings" || path[1] == "expense-submissions") {
		p.mockWorkflow(w, r, identity.Principal, path[2:], path[1] == "expense-submissions")
		return
	}
	method := http.MethodGet
	var sid, rid string
	var runOp string
	switch {
	case len(path) == 2 && path[0] == "travel" && path[1] == "expense-cases":
		runOp = "expense-cases"
	case len(path) == 1 && path[0] == "corpora":
	case len(path) == 1 && path[0] == "sessions":
		if r.Method == http.MethodPost {
			method, runOp = http.MethodPost, "create"
		} else if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET, POST")
			writeAPIError(w, 405, "method_not_allowed", "请求方法不支持", nil)
			return
		}
	case len(path) == 2 && path[0] == "sessions":
		sid, method, runOp = path[1], http.MethodDelete, "delete"
		if !workspace.ValidSessionID(sid) {
			writeAPIError(w, 400, "invalid_request", "会话 ID 无效", nil)
			return
		}
	case len(path) == 3 && path[0] == "sessions" && (path[2] == "events" || path[2] == "stream" || path[2] == "runs"):
		sid = path[1]
		if !workspace.ValidSessionID(sid) {
			writeAPIError(w, 400, "invalid_request", "会话 ID 无效", nil)
			return
		}
		if path[2] == "runs" {
			if r.Method == http.MethodPost {
				method, runOp = http.MethodPost, "submit"
			} else if r.Method != http.MethodGet {
				w.Header().Set("Allow", "GET, POST")
				writeAPIError(w, 405, "method_not_allowed", "请求方法不支持", nil)
				return
			}
		}
	case len(path) == 4 && path[0] == "runs" && path[2] == "artifacts":
		rid, runOp = path[1], "output"
	case len(path) == 2 && path[0] == "runs":
		rid, runOp = path[1], "get"
	case len(path) == 3 && path[0] == "runs" && path[2] == "cancel":
		rid, method, runOp = path[1], http.MethodPost, "cancel"
	default:
		writeAPIError(w, 404, "not_found", "资源不存在", nil)
		return
	}
	if (runOp == "get" || runOp == "cancel" || runOp == "output") && !workspace.ValidRunID(rid) {
		writeAPIError(w, 400, "invalid_request", "任务 ID 无效", nil)
		return
	}
	if !requireMethod(w, r, method) {
		return
	}
	if runOp == "output" {
		if !workspace.ValidOutputName(path[3]) {
			writeAPIError(w, 404, "not_found", "资源不存在", nil)
			return
		}
		if validatePlatformQuery(w, r, "", false, false, false) {
			// The download service checks the owner-bound run and session in one
			// snapshot inside its admission limit, not via a separate owners probe.
			p.outputs.download(w, r, identity.Principal, rid, path[3])
		}
		return
	}
	body, valid := validatePlatformBody(w, r, sid, rid)
	if !valid {
		return
	}
	if body.restartID != "" {
		rid = body.restartID
	}
	if body.corpusID != "" {
		if p.catalog == nil {
			unavailable(w)
			return
		}
		if _, err := p.catalog.Authorized(identity.Principal, body.corpusID); err != nil {
			writeAPIError(w, 404, "not_found", "资源不存在", nil)
			return
		}
	}
	// Ownership precedes all resource reads, subscriptions, cancellation and
	// future idempotent response replay. Missing storage never yields [] or 201.
	if sid != "" || rid != "" {
		if p.owners == nil {
			unavailable(w)
			return
		}
		if sid != "" {
			err = p.owners.AuthorizeSession(r.Context(), identity.Principal, sid)
		} else {
			err = p.owners.AuthorizeRun(r.Context(), identity.Principal, rid)
		}
		if errors.Is(err, workspace.ErrNotFound) {
			writeAPIError(w, 404, "not_found", "资源不存在", nil)
			return
		}
		if err != nil {
			unavailable(w)
			return
		}
	}
	sessionChild := len(path) == 3 && sid != ""
	paged := r.Method == http.MethodGet && (len(path) == 1 || sessionChild && path[2] == "runs")
	stream := sessionChild && path[2] == "stream"
	events := sessionChild && path[2] == "events"
	if !validatePlatformQuery(w, r, sid, stream, events, paged) {
		return
	}
	if runOp == "expense-cases" {
		p.expenseCases(w, r, identity.Principal)
		return
	}
	if stream && p.streams != nil && p.history != nil {
		p.serveSessionStream(w, r, identity, sid)
		return
	}
	if events && p.history != nil {
		p.history.serve(w, r, identity.Principal, sid)
		return
	}
	if paged && sid != "" && p.history != nil {
		p.history.serveRuns(w, r, identity.Principal, sid)
		return
	}
	if paged && path[0] == "corpora" && p.history != nil && p.catalog != nil {
		p.history.serveCorpora(w, r, identity.Principal, p.catalog)
		return
	}
	if paged && len(path) == 1 && path[0] == "sessions" && p.history != nil && p.history.db != nil && p.history.catalog != nil {
		p.history.serveSessions(w, r, identity.Principal)
		return
	}
	if (runOp == "create" || runOp == "submit") && body.mode != "" {
		p.admitBusiness(w, r, identity.Principal, sid, body)
		return
	}
	if runOp == "create" && p.sessions != nil {
		p.createSession(w, r, identity.Principal, body)
		return
	}
	if runOp == "delete" && p.sessions != nil {
		p.deleteEmptySession(w, r, identity.Principal, sid)
		return
	}
	if runOp != "" && runOp != "create" && runOp != "delete" && p.runs != nil {
		switch runOp {
		case "submit":
			p.submitRun(w, r, identity.Principal, sid, body)
		case "get":
			p.runSnapshot(w, r, identity.Principal, rid, false)
		case "cancel":
			p.runSnapshot(w, r, identity.Principal, rid, true)
		}
		return
	}
	unavailable(w)
}

func unavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	writeAPIError(w, 503, "service_unavailable", "持久存储、任务或安全投影尚未就绪", nil)
}

func (p *webPlatform) handleLocalLogin(w http.ResponseWriter, r *http.Request) {
	if p.local == nil || p.localLogin == nil {
		writeAPIError(w, 404, "not_found", "资源不存在", nil)
		return
	}
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	// JSON plus exact Origin/Host prevents login CSRF without a pre-login session;
	// authenticated Agent POSTs additionally require the bound CSRF token.
	if err := p.local.CheckOrigin(r); err != nil {
		writeAPIError(w, 403, "csrf_rejected", "请求来源校验失败", nil)
		return
	}
	var body struct {
		Token string `json:"login_token"`
	}
	if !decodeBody(w, r, &body, false, "login_token") {
		return
	}
	if len(body.Token) != 43 {
		writeAPIError(w, 401, "unauthenticated", "登录凭证无效", nil)
		return
	}
	principal, ok := p.localLogin(body.Token)
	if !ok {
		writeAPIError(w, 401, "unauthenticated", "登录凭证无效", nil)
		return
	}
	cookie, csrf, err := p.local.Issue(principal)
	if errors.Is(err, auth.ErrCapacity) {
		w.Header().Set("Retry-After", "1")
		writeAPIError(w, 503, "service_unavailable", "登录会话已达上限", nil)
		return
	}
	if err != nil {
		writeAPIError(w, 500, "internal_error", "无法建立登录会话", nil)
		return
	}
	http.SetCookie(w, cookie)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(struct {
		CSRF string `json:"csrf_token"`
	}{csrf})
}

func (p *webPlatform) shutdown(ctx context.Context) error {
	if p.lifecycle != nil {
		p.lifecycle.Stop() // Stop admission first; never block HTTP closure on join.
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.workspaces != nil {
		return p.workspaces.Close()
	}
	return nil
}

func (p *webPlatform) shutdownDone() <-chan struct{} {
	if p.lifecycle != nil {
		return p.lifecycle.Done()
	}
	return nil
}

func (p *webPlatform) join(prior error) error {
	if p.lifecycle != nil {
		return p.lifecycle.Close(prior)
	}
	if p.workspaces != nil {
		return errors.Join(prior, p.workspaces.Join())
	}
	return prior
}
