//go:build linux || darwin

package storage

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
)

func TestPostgresBusinessReservationCapacity(t *testing.T) {
	ctx := t.Context()
	d := postgresFixture(t)
	permit, root := startedFixture(t, d)
	const model = "fixture-model"
	create := func(owner auth.Principal, key string) (SessionDTO, error) {
		return d.CreateBusinessSession(ctx, permit, owner, key, "", root, model)
	}
	for _, tc := range []struct {
		owner     auth.Principal
		remaining int
		limit     error
	}{
		{pgOwner, businessSubjectSessions, ErrQuota},
		{auth.Principal{TenantID: pgOwner.TenantID, UserID: "other_user"}, businessSessions - businessSubjectSessions, ErrOverload},
	} {
		for i := 1; i < tc.remaining; i++ {
			if _, err := create(tc.owner, fmt.Sprintf("capacity_fill_%03d", i)); err != nil {
				t.Fatal(err)
			}
		}
		type attempt struct {
			key string
			s   SessionDTO
			err error
		}
		const clients = 8
		out := make(chan attempt, clients)
		start := make(chan struct{})
		for i := range clients {
			go func() {
				<-start
				key := fmt.Sprintf("capacity_race_%03d", i)
				s, err := create(tc.owner, key)
				out <- attempt{key, s, err}
			}()
		}
		close(start)
		var winner attempt
		var wins int
		for range clients {
			a := <-out
			if a.err == nil {
				winner = a
				wins++
			} else if !errors.Is(a.err, tc.limit) {
				t.Error(a.err)
			}
		}
		if wins != 1 {
			t.Fatalf("last reservation: got %d winners", wins)
		}
		s, err := create(tc.owner, winner.key)
		if err != nil || s.ID != winner.s.ID || s.ConversationID != winner.s.ConversationID {
			t.Fatal("creation replay at limit", err)
		}
		accept := func(prompt string) (AcceptedRun, error) {
			return d.AcceptBusinessRun(ctx, permit, tc.owner, s.ID, winner.key, prompt, "", "", model, fixtureQueueLimits)
		}
		a, err := accept("original")
		if err != nil || a.Replayed {
			t.Fatal("reserved request rejected", err)
		}
		replay, err := accept("original")
		if err != nil || !replay.Replayed || replay.RunID != a.RunID || !bytes.Equal(a.Response, replay.Response) {
			t.Fatal("changed acceptance", err)
		}
		if _, err := accept("changed"); !errors.Is(err, ErrIdempotencyConflict) {
			t.Fatal("modified request was replayed", err)
		}
	}
	var valid bool
	err := d.pool.QueryRowContext(ctx, `SELECT
	 (SELECT count(*) FROM `+d.schema+`.web_business_creations)=$1 AND
	 (SELECT count(*) FROM `+d.schema+`.web_business_conversations)=$1 AND
	 (SELECT count(*) FROM `+d.schema+`.web_business_budgets)=$1 AND
	 (SELECT count(*) FROM `+d.schema+`.web_sessions)=$1 AND
	 (SELECT count(*) FROM `+d.schema+`.web_runs)=2`, businessSessions).Scan(&valid)
	if err != nil || !valid {
		t.Fatal("reservation leaked or duplicated rows", err)
	}
}

func TestPostgresBusinessAllocationCapacity(t *testing.T) {
	ctx := t.Context()
	d := postgresFixture(t)
	permit, root := startedFixture(t, d)
	// Leave ordinary executor capacity available while business leases fill.
	limits := ExecutionLimits{Global: 16, PerTenant: 12}
	enqueue := func(p auth.Principal, i int) {
		t.Helper()
		key := fmt.Sprintf("allocation_fixture_%03d", i)
		s, err := d.CreateBusinessSession(ctx, permit, p, key, "", root, "fixture-model")
		if err != nil {
			t.Fatal(err)
		}
		_, err = d.AcceptBusinessRun(ctx, permit, p, s.ID, key, "fixture", "", "", "fixture-model", fixtureQueueLimits)
		if err != nil {
			t.Fatal(err)
		}
	}
	type attempt struct {
		c   *ClaimedRun
		err error
	}
	claims := func(n, want int) []*ClaimedRun {
		t.Helper()
		out := make(chan attempt, n)
		start := make(chan struct{})
		for range n {
			go func() {
				<-start
				c, err := d.ClaimNextWithBusiness(ctx, permit, limits)
				out <- attempt{c, err}
			}()
		}
		close(start)
		var got []*ClaimedRun
		for range n {
			a := <-out
			if a.err != nil {
				t.Error(a.err)
			}
			if a.c != nil {
				got = append(got, a.c)
			}
		}
		if len(got) != want {
			t.Fatalf("got %d claims, want %d", len(got), want)
		}
		return got
	}
	for i := range businessTenantAllocations + 1 {
		enqueue(pgOwner, i)
	}
	held := claims(5, businessTenantAllocations)
	for i := range businessAllocations - businessTenantAllocations + 1 {
		p := pgOwner
		p.TenantID = fmt.Sprintf("fixture_tenant_%d", i)
		enqueue(p, i)
	}
	held = append(held, claims(10, businessAllocations-businessTenantAllocations)...)
	var total, peak int
	err := d.pool.QueryRowContext(ctx, `SELECT sum(n),max(n) FROM (SELECT count(*) n FROM `+d.schema+`.web_business_allocations a JOIN `+d.schema+`.web_sessions s ON s.id=a.session_id GROUP BY s.tenant_id) slots`).Scan(&total, &peak)
	if err != nil || total != businessAllocations || peak != businessTenantAllocations {
		t.Fatal("allocation bounds", total, peak, err)
	}
	_, w, _, _ := createPGSession(t, d)
	chat := acceptFixture(t, d, permit, pgOwner, w.Journal.ID, "chat_at_capacity_key")
	if c := claims(1, 1)[0]; c.Business != nil || c.Binding.RunID != chat.RunID {
		t.Fatal("full business allocations blocked chat")
	}
	c := held[0]
	if err := d.ReleaseBusinessAllocation(ctx, permit, *c); err == nil {
		t.Fatal("released active allocation")
	}
	if _, err := d.FinalizeBusinessRun(ctx, permit, *c, run.CompletionEvidence{ExecutorStopped: true, CloseConfirmed: true}, appendBusinessEnding(t, d, c), nil); err != nil {
		t.Fatal(err)
	}
	claims(2, 0) // A terminal state alone is not confirmation of resource cleanup.
	if err := d.ReleaseBusinessAllocation(ctx, permit, *c); err != nil {
		t.Fatal(err)
	}
	resumed := claims(3, 1)[0]
	if resumed.Business == nil || resumed.Business.AllocationID == c.Business.AllocationID {
		t.Fatal("expected fresh reservation after release")
	}
}

func TestPostgresBusinessWebCapacity(t *testing.T) {
	if os.Getenv("CLAW_WEB_PROCESS_TEST") != "1" {
		t.Skip("requires explicit Web process opt-in")
	}
	ctx := t.Context()
	d := postgresFixture(t)
	f := newWebProcessFixture(t, d, true)
	app := f.start()
	app.login(t, f.roots.State, 0)
	const path = "/api/v1/sessions"
	const mode = `{"mode":"business_auto"}`
	wait := func(rid string, business bool) {
		t.Helper()
		until := time.Now().Add(20 * time.Second)
		for time.Now().Before(until) {
			var status string
			var done bool
			err := d.pool.QueryRowContext(ctx, `SELECT r.status, r.status='succeeded' AND (NOT $2 OR (
    EXISTS(SELECT 1 FROM `+d.schema+`.web_runs WHERE parent_run_id=r.id AND status='succeeded')
    AND NOT EXISTS(SELECT 1 FROM `+d.schema+`.web_business_allocations WHERE session_id=r.session_id)))
    FROM `+d.schema+`.web_runs r WHERE r.id=$1`, rid, business).Scan(&status, &done)
			if err != nil || status != "queued" && status != "running" && status != "succeeded" {
				t.Fatal("execution failed", status, err)
			}
			if done {
				return
			}
			time.Sleep(30 * time.Millisecond)
		}
		t.Fatal("execution or release timed out")
	}
	empty := func(dir string) {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 0 {
			t.Fatal("unexpected retained directories or trace records", len(entries), err)
		}
	}
	var first browserSubmission
	var child string
	const rounds = 33
	for i := range rounds {
		sid := app.resourceID(t, path, mode, 201)
		rid := app.resourceID(t, path+"/"+sid+"/runs", `{"mode":"business_auto","prompt":"北京国贸酒店，明天到后天，两个人，每晚预算600元"}`, 202)
		wait(rid, true)
		pair := browserSubmission{ID: rid, Session: sid}
		derived := checkBusinessPair(t, d, app, pair, "hotel_recommendation", 1)
		if i == 0 {
			first, child = pair, derived
		}
		empty(filepath.Join(f.roots.State, "business-mock"))
		empty(filepath.Join(f.traces, "_records"))
	}
	app.stop(t)
	app = f.start()
	app.login(t, f.roots.State, 0)
	checkFirst := func() {
		t.Helper()
		if checkBusinessPair(t, d, app, first, "hotel_recommendation", 1) != child {
			t.Fatal("first result replaced")
		}
	}
	checkFirst()
	for i := rounds; i < businessSubjectSessions; i++ {
		app.resourceID(t, path, mode, 201)
	}
	app.request(t, "POST", path, mode, 429)
	app.login(t, f.roots.State, 1)
	for i := businessSubjectSessions; i < businessSessions; i++ {
		app.resourceID(t, path, mode, 201)
	}
	app.request(t, "POST", path, mode, 503)
	app.login(t, f.roots.State, 0)
	checkFirst()
	var sessions, results, receipts int
	err := d.pool.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM `+d.schema+`.web_business_budgets),
 (SELECT count(*) FROM `+d.schema+`.web_business_results),
 (SELECT count(*) FROM `+d.schema+`.web_events WHERE event_type='tool/result')`).Scan(&sessions, &results, &receipts)
	if err != nil || sessions != businessSessions || results != 2*rounds || receipts != rounds {
		t.Fatal("unexpected retained inventory", sessions, results, receipts, err)
	}
	sid := app.resourceID(t, path, `{"corpus_id":"c_fixture001"}`, 201)
	rid := app.resourceID(t, path+"/"+sid+"/runs", `{"prompt":"read fixture"}`, 202)
	wait(rid, false)
	app.stop(t)
	if _, err := os.Stat(filepath.Join(f.traces, "_records", rid+".json")); err != nil {
		t.Fatal("ordinary trace missing", err)
	}
	t.Logf("%d sessions, %d results, %d receipts; chat executed at capacity", sessions, results, receipts)
}
