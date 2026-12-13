package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
)

type deleteServiceFixture struct {
	sessionService
	calls int
	err   error
}

func (s *deleteServiceFixture) DeleteEmpty(_ context.Context, p auth.Principal, sid string) error {
	s.calls++
	if p != webOwner || sid != "s_fixture001" {
		return errors.New("unexpected delete target")
	}
	return s.err
}

func TestDeleteEmptySessionRoute(t *testing.T) {
	const path = "/api/v1/sessions/s_fixture001"
	m, err := auth.New("http://127.0.0.1:8787", false, 10, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name               string
		principal          auth.Principal
		method, path, body string
		status             int
		code               string
	}{
		{"owner", webOwner, "DELETE", path, "", 204, ""},
		{"no_login", auth.Principal{}, "DELETE", path, "", 401, "unauthenticated"},
		{"foreign_user", auth.Principal{TenantID: webOwner.TenantID, UserID: "other"}, "DELETE", path, "", 404, "not_found"},
		{"foreign_tenant", auth.Principal{TenantID: "other", UserID: webOwner.UserID}, "DELETE", path, "", 404, "not_found"},
		{"missing", webOwner, "DELETE", "/api/v1/sessions/s_missing001", "", 404, "not_found"},
		{"wrong_method", webOwner, "GET", path, "", 405, "method_not_allowed"},
		{"missing_csrf", webOwner, "DELETE", path, "", 403, "csrf_rejected"},
		{"foreign_origin", webOwner, "DELETE", path, "", 403, "csrf_rejected"},
		{"body", webOwner, "DELETE", path, `{"user_id":"other"}`, 400, "invalid_request"},
		{"chunked", webOwner, "DELETE", path, "{}", 400, "invalid_request"},
		{"query", webOwner, "DELETE", path + "?tenant_id=other", "", 400, "invalid_request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cookie *http.Cookie
			var csrf string
			if tc.principal.Valid() {
				var err error
				cookie, csrf, err = m.Issue(tc.principal)
				if err != nil {
					t.Fatal(err)
				}
			}
			service := &deleteServiceFixture{}
			platform := &webPlatform{auth: m, owners: &fixtureOwners{}, sessions: service}
			req := platformRequest(tc.method, tc.path, tc.body, cookie, csrf)
			req.Header.Del("Idempotency-Key")
			req.Header.Set("X-User-ID", webOwner.UserID)
			req.Header.Set("X-Tenant-ID", webOwner.TenantID)
			switch tc.name {
			case "missing_csrf":
				req.Header.Del("X-CSRF-Token")
			case "foreign_origin":
				req.Header.Set("Origin", "https://other.invalid")
			case "chunked":
				req.ContentLength = -1
				req.TransferEncoding = []string{"chunked"}
			}
			rec := httptest.NewRecorder()
			platform.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status %d, want %d", rec.Code, tc.status)
			}
			if tc.status == 204 {
				if rec.Body.Len() != 0 || service.calls != 1 {
					t.Fatal("delete did not dispatch exactly once with an empty response")
				}
				return
			}
			var envelope errorEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil || envelope.Error.Code != tc.code || service.calls != 0 {
				t.Fatalf("unexpected rejection %s, calls=%d", rec.Body, service.calls)
			}
			if tc.status == 405 && rec.Header().Get("Allow") != "DELETE" {
				t.Fatal("missing Allow: DELETE")
			}
		})
	}
}

func TestDeleteEmptySessionErrorResponse(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{storage.ErrSessionBusy, 409, "session_busy"}, {storage.ErrSessionNotEmpty, 409, "session_not_empty"}, {storage.ErrDeletionInProgress, 409, "deletion_in_progress"},
		{errors.Join(errCreationRetained, workspace.ErrNotFound), 503, "service_unavailable"},
		{errors.Join(errCreationRetained, storage.ErrSessionNotEmpty), 503, "service_unavailable"},
		{errors.New("PRIVATE_TEST_CAUSE"), 503, "service_unavailable"},
	} {
		rec := httptest.NewRecorder()
		writeDeleteError(rec, tc.err)
		assertAPIError(t, rec, tc.status)
		var env errorEnvelope
		if json.Unmarshal(rec.Body.Bytes(), &env) != nil || env.Error.Code != tc.code || strings.Contains(rec.Body.String(), "PRIVATE_TEST_CAUSE") {
			t.Fatal("incorrect public error", rec.Body)
		}
		if tc.status == 503 && rec.Header().Get("Retry-After") == "" {
			t.Fatal("missing retry advice")
		}
	}
}
