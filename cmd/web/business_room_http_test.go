package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

type adapterDetail struct {
	run.Snapshot
	Result *storage.BusinessResult `json:"business_result"`
}

// Stand in for the queue and persisted snapshots. Only the test drives
// execution; a GET can only return a previously published result.
type adapterHTTPStore struct {
	businessHTTPFixture
	fixtureOwners
	details map[string]adapterDetail
}

func (s *adapterHTTPStore) AuthorizeRun(_ context.Context, p auth.Principal, id string) error {
	if _, ok := s.details[id]; !ok || p != webOwner {
		return workspace.ErrNotFound
	}
	return nil
}

func (s *adapterHTTPStore) GetRunDetail(ctx context.Context, p auth.Principal, id string) (run.Snapshot, *storage.BusinessResult, error) {
	if err := s.AuthorizeRun(ctx, p, id); err != nil {
		return run.Snapshot{}, nil, err
	}
	d := s.details[id]
	return d.Snapshot, d.Result, nil
}

func (s *adapterHTTPStore) publish(t *testing.T, claim storage.ClaimedRun, ev storage.ClaimedEvidence, c *storage.BusinessCandidate, childID string) {
	t.Helper()
	authorization := run.BusinessAuthorizationNotRequired
	if claim.Business.SelectionRequested {
		authorization = run.BusinessAuthorizationChanged
		if len(s.grants) == 1 && s.grants[0] == claim.Business.Grant && s.selection == claim.Business.Grant.Reference(claim.Owner) {
			authorization = run.BusinessAuthorizationCurrent
		}
	}
	decision, err := run.DecideBusinessPublication(run.Running, run.Succeeded, authorization, c != nil)
	if err != nil || decision != run.BusinessPublishVerified {
		t.Fatalf("publication: %v, %v", decision, err)
	}
	snap := queuedSnapshot(claim.Binding.RunID)
	reason := "model_stopped"
	snap.Status, snap.Version, snap.Reason = run.Succeeded, "3", &reason
	snap.StartedAt, snap.FinishedAt = &snap.CreatedAt, &snap.CreatedAt
	before, start, end := strconv.FormatInt(claim.BeforeSeq, 10), strconv.FormatInt(claim.BeforeSeq+1, 10), strconv.FormatInt(ev.EndSeq, 10)
	snap.EventRange = run.EventRange{BeforeSeq: &before, StartSeq: &start, EndSeq: &end}
	result := &storage.BusinessResult{SchemaVersion: 1, Capability: c.Capability, CapabilityVersion: c.CapabilityVersion, Kind: c.Kind, Data: c.Data}
	if childID != "" {
		if c.Kind != "routed" || len(c.Data) != 0 || len(c.Binding) == 0 || c.ChildPrompt == "" {
			t.Fatal("invalid derivation")
		}
		result.Data = webHotelJSON(t, map[string]string{"child_run_id": childID})
		s.details[childID] = adapterDetail{Snapshot: queuedSnapshot(childID)}
	}
	s.details[snap.ID] = adapterDetail{snap, result}
}

func TestRoomAdapterSharedHTTP(t *testing.T) {
	grant := expenseTestGrant("EXP-1001")
	cfg, err := roomConfig(&expenseAccess{owner: webOwner, grant: grant}, roomAdapter())
	if err != nil {
		t.Fatal(err)
	}
	script := cfg.Main.Backend.(*roomScript)
	for _, tc := range []struct {
		capability, prompt, kind string
		version                  uint32
		reads                    int
	}{
		{"meeting_room", roomQuery, "room_available", 2, 1},
		{webHotelCapability, "北京国贸酒店，明天到后天，两个人，每晚预算600元", "hotel_recommendation", webHotelVersion, 1},
		{expenseCapability, "帮我预审选中的报销单", "expense_precheck", expenseVersion, 2},
	} {
		t.Run(tc.capability, func(t *testing.T) {
			calls := script.calls.Load()
			chat := &fixtureRuns{}
			p, _, _, do := runPlatform(t, chat)
			s := &adapterHTTPStore{details: make(map[string]adapterDetail)}
			s.snapshot = queuedSnapshot("r_fixture001")
			s.grants = []storage.BusinessGrant{grant}
			s.accepted = storage.AcceptedRun{RunID: s.snapshot.ID, Response: webHotelJSON(t, s.snapshot)}
			p.business = s.service()
			p.business.db, p.owners = s, s
			rec := do("POST", "/api/v1/sessions", `{"mode":"business_auto"}`)
			var dto storage.SessionDTO
			if rec.Code != 201 || json.Unmarshal(rec.Body.Bytes(), &dto) != nil || dto.Mode != storage.BusinessMode || dto.ID != s.snapshot.SessionID {
				t.Fatal(rec.Code, rec.Body)
			}
			body := map[string]string{"mode": storage.BusinessMode, "prompt": tc.prompt}
			if tc.capability == expenseCapability {
				body["selection_ref"] = grant.Reference(webOwner)
			}
			rec = do("POST", "/api/v1/sessions/"+dto.ID+"/runs", string(webHotelJSON(t, body)))
			location := rec.Header().Get("Location")
			var queued run.Snapshot
			if rec.Code != 202 || json.Unmarshal(rec.Body.Bytes(), &queued) != nil || queued.Status != run.Queued || queued.ID != s.accepted.RunID || location != s.accepted.Location() || s.notifications != 1 || s.owner != webOwner || s.sid != dto.ID || s.prompt != tc.prompt || s.selection != body["selection_ref"] {
				t.Fatal(rec.Code, rec.Body)
			}
			s.details[queued.ID] = adapterDetail{Snapshot: queued}
			read := func(path string) adapterDetail {
				t.Helper()
				rec := do("GET", path, "")
				var d adapterDetail
				if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &d) != nil || d.SessionID != dto.ID {
					t.Fatal(rec.Code, rec.Body)
				}
				for _, secret := range []string{"private-42", "tomorrow-10", roomToolName, grant.ResourceKey, "child_prompt", "binding"} {
					if strings.Contains(rec.Body.String(), secret) {
						t.Fatal("leaked private field", secret)
					}
				}
				return d
			}
			if got := read(location); got.Status != run.Queued || got.Result != nil {
				t.Fatal("published before execution")
			}
			execute := controlledTravelRun(t, cfg)
			work, trace := webHotelTestDir(t), webHotelTestDir(t)
			parent := webHotelTestClaim(run.BusinessRoute, queued.ID, 1)
			parent.Owner, parent.SessionID, parent.Prompt = s.owner, s.sid, s.prompt
			if s.selection != "" {
				parent.Business.SelectionRequested, parent.Business.Grant = true, grant
				parent.Business.Capability, parent.Business.CapabilityVersion = grant.Capability, expenseVersion
			}
			ev, route := execute(work, trace, parent)
			const childID = "r_child0001"
			s.publish(t, parent, ev, route, childID)
			root := read(location)
			var link map[string]string
			if root.ID != queued.ID || root.Status != run.Succeeded || root.Result == nil || root.Result.Kind != "routed" || root.Result.Capability != tc.capability || root.Result.CapabilityVersion != tc.version || json.Unmarshal(root.Result.Data, &link) != nil || len(link) != 1 || link["child_run_id"] != childID {
				t.Fatal("wrong parent result", root.Result)
			}
			path := "/api/v1/runs/" + link["child_run_id"]
			unauth := httptest.NewRecorder()
			p.ServeHTTP(unauth, platformRequest("GET", path, "", nil, ""))
			assertAPIError(t, unauth, 401)
			assertAPIError(t, do("GET", "/api/v1/runs/r_unknown01", ""), 404)
			if got := read(path); got.Status != run.Queued || got.Result != nil {
				t.Fatal("published before tool call")
			}
			child := webHotelTestClaim(run.BusinessReadOnly, childID, ev.EndSeq)
			child.Owner, child.SessionID, child.Prompt = parent.Owner, parent.SessionID, route.ChildPrompt
			child.Business.Capability, child.Business.CapabilityVersion, child.Business.Binding = route.Capability, route.CapabilityVersion, route.Binding
			child.Business.SelectionRequested, child.Business.Grant = parent.Business.SelectionRequested, parent.Business.Grant
			ev, card := execute(work, trace, child)
			reads := 0
			for _, e := range ev.Events {
				if e.Type == session.TypeToolResult {
					reads++
				}
			}
			if reads != tc.reads {
				t.Fatalf("got %d tool receipts, want %d", reads, tc.reads)
			}
			s.publish(t, child, ev, card, "")
			for range 2 {
				got := read(path)
				if got.ID != childID || got.Status != run.Succeeded || got.Result == nil || got.Result.Kind != tc.kind || got.Result.Capability != tc.capability || got.Result.CapabilityVersion != tc.version || string(got.Result.Data) != string(card.Data) {
					t.Fatal("wrong card", got.Result)
				}
				if tc.capability == "meeting_room" && string(got.Result.Data) != `{"mock":true,"room":"青山","capacity":8}` {
					t.Fatal("wrong room projection", string(got.Result.Data))
				}
			}
			if script.calls.Load()-calls != 3 || chat.calls.Load() != 0 || s.notifications != 1 {
				t.Fatal("expected one route, two child turns and no chat or replay")
			}
		})
	}
}
