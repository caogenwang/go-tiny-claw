package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
)

// Only persistence is substituted: requests go through the actual HTTP router.
type businessHTTPFixture struct {
	calls, notifications, lost                  int
	owner                                       auth.Principal
	key, group, sid, prompt, selection, version string
	accepted                                    storage.AcceptedRun
	snapshot                                    run.Snapshot
	result                                      *storage.BusinessResult
	err                                         error
	grants                                      []storage.BusinessGrant
}

func (f *businessHTTPFixture) ListBusinessGrants(_ context.Context, p auth.Principal, capability string) ([]storage.BusinessGrant, error) {
	f.owner = p
	if capability != "expense" {
		return nil, errors.New("wrong namespace")
	}
	return f.grants, f.err
}

func TestBusinessHTTPExpenseCases(t *testing.T) {
	p, _, _, do := runPlatform(t, &fixtureRuns{})
	const path = "/api/v1/travel/expense-cases"
	g := storage.BusinessGrant{Capability: "expense", ResourceKey: "EXP-1001", GrantVersion: 2, ResourceVersion: "mock-materials-v1", PolicyVersion: "mock-rules-v1"}
	stale := g
	stale.PolicyVersion = "old"
	f := &businessHTTPFixture{grants: []storage.BusinessGrant{stale, g}}
	p.business = f.service()
	rec := do("GET", path, "")
	if rec.Code != 200 || f.owner != webOwner || strings.TrimSpace(rec.Body.String()) != `{"items":[{"selection_ref":"`+g.Reference(webOwner)+`","display_name":"差旅报销单 A"}]}` {
		t.Fatal(rec.Code, rec.Body)
	}
	if rec := do("GET", path+"?case_id=x", ""); rec.Code != 400 {
		t.Fatal(rec.Code)
	}
	p.business.enabled = false
	if rec := do("GET", path, ""); rec.Code != 503 {
		t.Fatal(rec.Code)
	}
}

func (f *businessHTTPFixture) service() *webBusinessService {
	return &webBusinessService{db: f, enabled: true, notify: func() { f.notifications++ }, lost: func() { f.lost++ }}
}

func (f *businessHTTPFixture) CreateBusinessSession(_ context.Context, _ *scheduler.Permit, owner auth.Principal, key, group, _, _ string) (storage.SessionDTO, error) {
	f.calls++
	f.owner, f.key, f.group = owner, key, group
	return storage.SessionDTO{ID: "s_fixture001", Mode: storage.BusinessMode, ConversationID: group, CreatedAt: f.snapshot.CreatedAt}, f.err
}

func (f *businessHTTPFixture) AcceptBusinessRun(_ context.Context, _ *scheduler.Permit, owner auth.Principal, sid, key, prompt, selection, version, _ string, _ storage.QueueLimits) (storage.AcceptedRun, error) {
	f.calls++
	f.owner, f.sid, f.key, f.prompt, f.selection, f.version = owner, sid, key, prompt, selection, version
	return f.accepted, f.err
}

func (f *businessHTTPFixture) GetRunDetail(_ context.Context, owner auth.Principal, rid string) (run.Snapshot, *storage.BusinessResult, error) {
	f.calls++
	f.owner = owner
	if rid != f.snapshot.ID {
		return run.Snapshot{}, nil, errors.New("wrong run")
	}
	return f.snapshot, f.result, f.err
}

const businessSubmitPath = "/api/v1/sessions/s_fixture001/runs"

func TestBusinessHTTPFollowupReplayAndDetail(t *testing.T) {
	chat := &fixtureRuns{}
	p, _, _, do := runPlatform(t, chat)
	f := &businessHTTPFixture{snapshot: queuedSnapshot("r_fixture001")}
	p.business = f.service()
	group, version := "conv_"+strings.Repeat("a", 43), "ctx_"+strings.Repeat("b", 43)
	const key = "fixture_key_123456789"
	rec := do("POST", "/api/v1/sessions", `{"mode":"business_auto","conversation_id":"`+group+`"}`)
	var s storage.SessionDTO
	if rec.Code != 201 || json.Unmarshal(rec.Body.Bytes(), &s) != nil || s.ConversationID != group || s.Mode != storage.BusinessMode || s.ID != f.snapshot.SessionID || f.owner != webOwner || f.key != key || f.group != group {
		t.Fatal("wrong business session", rec.Code, rec.Body)
	}
	raw, err := json.Marshal(f.snapshot)
	if err != nil {
		t.Fatal(err)
	}
	f.accepted = storage.AcceptedRun{RunID: f.snapshot.ID, Response: raw}
	for _, replay := range []bool{false, true} {
		f.accepted.Replayed = replay
		rec = do("POST", businessSubmitPath, `{"mode":"business_auto","prompt":"  两人\n","context_version":"`+version+`"}`)
		if rec.Code != 202 || !bytes.Equal(rec.Body.Bytes(), raw) || rec.Header().Get("Location") != f.accepted.Location() || f.notifications != 1 {
			t.Fatal("acceptance or replay changed", rec.Code, rec.Body, f.notifications)
		}
		if f.sid != s.ID || f.owner != webOwner || f.key != key || f.prompt != "  两人\n" || f.version != version || f.selection != "" {
			t.Fatal("followup inputs changed")
		}
	}
	// Closing intake must not make previously accepted results unreadable.
	p.business.enabled = false
	before, start, end, reason := "1", "2", "3", "model_stopped"
	f.snapshot.Status, f.snapshot.Reason, f.snapshot.Version = run.Succeeded, &reason, "3"
	f.snapshot.StartedAt, f.snapshot.FinishedAt = &s.CreatedAt, &s.CreatedAt
	f.snapshot.EventRange = run.EventRange{BeforeSeq: &before, StartSeq: &start, EndSeq: &end}
	f.result = &storage.BusinessResult{SchemaVersion: 1, Kind: "routed", Capability: "hotel", CapabilityVersion: 1, Data: json.RawMessage(`{"child_run_id":"r_child001"}`)}
	rec = do("GET", f.accepted.Location(), "")
	var detail struct {
		run.Snapshot
		Result *storage.BusinessResult `json:"business_result"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &detail) != nil || detail.ID != f.snapshot.ID || detail.Result == nil || detail.Result.Kind != "routed" || !bytes.Equal(detail.Result.Data, f.result.Data) || chat.calls.Load() != 0 || f.calls != 4 {
		t.Fatal("wrong business detail", rec.Code, rec.Body)
	}
}

func TestBusinessHTTPAdmissionGates(t *testing.T) {
	chat := &fixtureRuns{}
	p, cookie, csrf, do := runPlatform(t, chat)
	f := &businessHTTPFixture{}
	p.business = f.service()
	const body = `{"mode":"business_auto","prompt":"hotel"}`
	for _, enabled := range []bool{false, true} {
		p.business.enabled = enabled
		rec := do("GET", "/auth/session", "")
		var flags struct {
			Enabled bool `json:"business_auto"`
		}
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &flags) != nil || flags.Enabled != enabled {
			t.Fatal("incorrect advertised intake", rec.Body)
		}
		if !enabled {
			assertAPIError(t, do("POST", businessSubmitPath, body), 503)
			assertAPIError(t, do("POST", "/api/v1/sessions", `{"mode":"business_auto"}`), 503)
		}
	}
	for _, tc := range []struct{ path, body string }{
		{"/api/v1/sessions", `{"mode":"business_auto","corpus_id":"c_fixture001"}`},
		{"/api/v1/sessions", `{"conversation_id":"conv_` + strings.Repeat("a", 43) + `"}`},
		{businessSubmitPath, `{"mode":"business_auto","prompt":"x","context_version":null}`},
		{businessSubmitPath, `{"mode":"business_auto","prompt":"x","parent_run_id":"r_fixture001"}`},
		{businessSubmitPath, `{"mode":"business_auto","prompt":"` + strings.Repeat("人", 683) + `"}`},
		{businessSubmitPath, `{"prompt":"x","selection_ref":"ref1"}`},
	} {
		assertAPIError(t, do("POST", tc.path, tc.body), 400)
	}
	assertAPIError(t, do("POST", "/api/v1/sessions/s_missing001/runs", body), 404)
	assertAPIError(t, do("GET", "/api/v1/runs/r_missing001", ""), 404)
	for _, missingKey := range []bool{false, true} {
		req := platformRequest("POST", businessSubmitPath, body, cookie, csrf)
		status := 403
		if missingKey {
			req.Header.Del("Idempotency-Key")
			status = 400
		} else {
			req.Header.Del("X-CSRF-Token")
		}
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		assertAPIError(t, rec, status)
	}
	if f.calls != 0 || chat.calls.Load() != 0 {
		t.Fatal("rejected request reached storage")
	}
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{storage.ErrBusinessContext, 409, "business_context_stale"},
		{storage.ErrBusinessSessionUsed, 409, "business_session_used"},
		{storage.ErrBusinessKind, 409, "session_mode_mismatch"},
		{scheduler.ErrPermitLost, 503, "service_unavailable"},
	} {
		f.err = errors.Join(tc.err, errors.New("INTERNAL_SENTINEL"))
		rec := do("POST", businessSubmitPath, body)
		assertAPIError(t, rec, tc.status)
		if !strings.Contains(rec.Body.String(), `"code":"`+tc.code+`"`) || strings.Contains(rec.Body.String(), "INTERNAL_SENTINEL") {
			t.Fatal(rec.Body)
		}
	}
	if f.lost != 1 || f.notifications != 0 || chat.calls.Load() != 0 {
		t.Fatal("unexpected wakeup, permit handling or chat fallback")
	}
}
