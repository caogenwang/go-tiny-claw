//go:build linux || darwin

package storage

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
)

type browserSubmission struct{ ID, Session, Group string }

func (f webProcessFixture) businessBrowser(t *testing.T, app *outputProcess, scenario, group string) browserSubmission {
	t.Helper()
	return f.observeBusinessBrowser(t, app, scenario, group, nil)
}

func (f webProcessFixture) observeBusinessBrowser(t *testing.T, app *outputProcess, scenario, group string, ready func()) browserSubmission {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "testdata/business-browser.mjs", os.Getenv("CLAW_WEB_BROWSER_BIN"), app.origin, filepath.Join(f.roots.State, "local-login.json"), scenario, group)
	var stage bytes.Buffer
	cmd.Stderr = &stage
	resume, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer resume.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		if cmd.ProcessState == nil {
			_ = cmd.Wait()
		}
	}()
	reader := bufio.NewReader(stdout)
	if ready != nil {
		if line, err := reader.ReadString('\n'); err != nil || line != "ready\n" {
			_ = cmd.Wait()
			t.Fatalf("browser not ready (%s)", stage.String())
		}
		ready()
		if scenario == "offline" {
			if _, err = io.WriteString(resume, "online\n"); err != nil {
				t.Fatal(err)
			}
		}
	}
	raw, err := io.ReadAll(reader)
	if waitErr := cmd.Wait(); waitErr != nil {
		err = waitErr
	}
	if err != nil {
		t.Fatalf("browser %s: %v (%s)", scenario, err, stage.String())
	}
	var submission browserSubmission
	if json.Unmarshal(raw, &submission) != nil || group == "" && (!workspace.ValidRunID(submission.ID) || !workspace.ValidSessionID(submission.Session) || !ValidConversationID(submission.Group)) {
		t.Fatal("invalid browser submission")
	}
	return submission
}

func businessDetail(t *testing.T, app *outputProcess, id, kind string) BusinessResult {
	t.Helper()
	_, raw := app.request(t, "GET", "/api/v1/runs/"+id, "", 200)
	if bytes.Contains(raw, []byte("preparation")) || bytes.Contains(raw, []byte("case_id")) || bytes.Contains(raw, []byte("offer_id")) {
		t.Fatal("private preparation data in public response")
	}
	var detail struct {
		ID, Status string
		Result     BusinessResult `json:"business_result"`
	}
	if json.Unmarshal(raw, &detail) != nil || detail.ID != id || detail.Status != "succeeded" || detail.Result.Kind != kind {
		t.Fatalf("want %s, got %s/%s", kind, detail.Status, detail.Result.Kind)
	}
	if kind == "unavailable" {
		var data struct{ Reason string }
		if json.Unmarshal(detail.Result.Data, &data) != nil || data.Reason != "authorization_changed" || bytes.Contains(raw, []byte("128560")) || bytes.Contains(raw, []byte("TR-4107")) || bytes.Contains(raw, []byte("child_run_id")) {
			t.Fatal("stale grant exposed result or wrong denial")
		}
	}
	return detail.Result
}

// Match the browser submission and the public route against both committed
// intervals. Neither the read-only child nor its receipts may be duplicated.
func checkBusinessPair(t *testing.T, d *DB, app *outputProcess, s browserSubmission, kind string, receipts int) string {
	t.Helper()
	route := businessDetail(t, app, s.ID, "routed")
	var child struct {
		ID string `json:"child_run_id"`
	}
	if json.Unmarshal(route.Data, &child) != nil || !workspace.ValidRunID(child.ID) {
		t.Fatal("missing derived run")
	}
	businessDetail(t, app, child.ID, kind)
	var valid bool
	err := d.pool.QueryRowContext(t.Context(), `SELECT p.end_seq=c.before_seq AND c.end_seq=s.head_seq
 AND p.business_deadline=c.business_deadline AND p.business_grant_version IS NOT DISTINCT FROM c.business_grant_version
 AND (SELECT count(*) FROM `+d.schema+`.web_business_results WHERE session_id=s.id)=2
 AND (SELECT count(*) FROM `+d.schema+`.web_business_results WHERE session_id=s.id AND run_id=c.id AND preparation_v1 IS NOT NULL)=1
 AND (SELECT count(*) FROM `+d.schema+`.web_events WHERE session_id=s.id AND run_id=p.id AND seq>p.before_seq AND seq<=p.end_seq)=p.end_seq-p.before_seq
 AND (SELECT count(*) FROM `+d.schema+`.web_events WHERE session_id=s.id AND run_id=c.id AND seq>c.before_seq AND seq<=c.end_seq)=c.end_seq-c.before_seq
 AND (SELECT count(*) FROM `+d.schema+`.web_events WHERE session_id=s.id AND event_type='tool/result')=$4
 AND (SELECT count(*) FROM `+d.schema+`.web_events WHERE session_id=s.id AND run_id=c.id AND seq>c.before_seq AND seq<=c.end_seq AND event_type='tool/result')=$4
 FROM `+d.schema+`.web_runs p JOIN `+d.schema+`.web_runs c ON c.parent_run_id=p.id AND c.session_id=p.session_id
 JOIN `+d.schema+`.web_sessions s ON s.id=p.session_id WHERE p.id=$1 AND c.id=$2 AND s.id=$3 AND p.status='succeeded' AND c.status='succeeded'`, s.ID, child.ID, s.Session, receipts).Scan(&valid)
	if err != nil || !valid {
		t.Fatal("invalid persisted business pair", err)
	}
	return child.ID
}

func TestPostgresWebBusinessProcess(t *testing.T) {
	if os.Getenv("CLAW_WEB_PROCESS_TEST") != "1" || os.Getenv("CLAW_WEB_BROWSER_BIN") == "" {
		t.Skip("requires explicit Web process and Chrome opt-in")
	}
	ctx := t.Context()
	d := postgresFixture(t)
	f := newWebProcessFixture(t, d, true)
	start := func() *outputProcess {
		app := f.start()
		app.login(t, f.roots.State, 0)
		return app
	}
	if err := changed(d.pool.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_business_grants
 (tenant_id,user_id,capability,resource_key,allowed,grant_version,resource_version,policy_version)
 VALUES ($1,$2,'expense','EXP-1001',true,1,'mock-materials-v1','mock-rules-v1')`, pgOwner.TenantID, pgOwner.UserID)); err != nil {
		t.Fatal(err)
	}
	grant := func(allowed bool) {
		t.Helper()
		if err := changed(d.pool.ExecContext(ctx, `UPDATE `+d.schema+`.web_business_grants SET allowed=$1,grant_version=grant_version+1 WHERE tenant_id=$2 AND user_id=$3 AND capability='expense' AND resource_key='EXP-1001'`, allowed, pgOwner.TenantID, pgOwner.UserID)); err != nil {
			t.Fatal(err)
		}
	}
	app := start()
	browser := func(scenario, group string) browserSubmission {
		t.Helper()
		return f.businessBrowser(t, app, scenario, group)
	}
	expense := browser("expense", "")
	child := checkBusinessPair(t, d, app, expense, "expense_precheck", 2)
	app.stop(t)
	app = start()
	browser("expense", expense.Group)
	if checkBusinessPair(t, d, app, expense, "expense_precheck", 2) != child {
		t.Fatal("restart changed the derived run")
	}
	t.Log("completed expense and committed receipts survived graceful restart")

	// Pin the sole executor without changing queue state or production clocks.
	sid := app.resourceID(t, "/api/v1/sessions", `{}`, 201)
	chat := app.resourceID(t, "/api/v1/sessions/"+sid+"/runs", `{"prompt":"pause-for-state-test"}`, 202)
	select {
	case <-f.blocked:
	case <-time.After(8 * time.Second):
		t.Fatal("chat did not occupy executor")
	}
	stopped := browser("cancel", "")
	stale := browser("stale", "")
	hotel := browser("queued", "")
	grant(false)
	businessDetail(t, app, expense.ID, "unavailable")
	businessDetail(t, app, child, "unavailable")
	browser("denied", expense.Group)
	grant(true)
	businessDetail(t, app, child, "unavailable")
	var ready bool
	err := d.pool.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT FROM `+d.schema+`.web_runs WHERE id=$1 AND status='running') AND
 EXISTS(SELECT FROM `+d.schema+`.web_runs WHERE id=$2 AND status='canceled' AND reason='user_canceled' AND started_at IS NULL) AND
 EXISTS(SELECT FROM `+d.schema+`.web_runs WHERE id=$3 AND status='queued' AND business_grant_version=1) AND
 EXISTS(SELECT FROM `+d.schema+`.web_runs WHERE id=$4 AND status='queued')`, chat, stopped.ID, stale.ID, hotel.ID).Scan(&ready)
	if err != nil || !ready {
		t.Fatal("wrong pre-crash queue state", err)
	}
	t.Log("queued cancellation persisted; revocation and regrant hid prior results")
	// Only this test's child process is killed. Leave the DB and state directory intact.
	if err := app.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-app.done
	f.unblock()
	app = start()
	browser("hotel", hotel.Group)
	checkBusinessPair(t, d, app, hotel, "hotel_recommendation", 1)
	browser("cancel", stopped.Group)
	browser("denied", stale.Group)
	browser("denied", expense.Group)
	businessDetail(t, app, stale.ID, "unavailable")
	businessDetail(t, app, child, "unavailable")
	app.stop(t)
	var recovered bool
	err = d.pool.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT FROM `+d.schema+`.web_runs r JOIN `+d.schema+`.web_sessions s ON r.session_id=s.id WHERE r.id=$1 AND r.status='interrupted' AND r.reason='executor_lost' AND s.recovery_required) AND
 EXISTS(SELECT FROM `+d.schema+`.web_runs WHERE id=$2 AND status='canceled' AND started_at IS NULL) AND
 EXISTS(SELECT FROM `+d.schema+`.web_runs a JOIN `+d.schema+`.web_runs b ON a.finished_at<=b.started_at WHERE a.id=$3 AND b.id=$4 AND a.business_grant_version=1) AND
 NOT EXISTS(SELECT FROM `+d.schema+`.web_runs WHERE parent_run_id IN ($2,$3)) AND
 NOT EXISTS(SELECT FROM `+d.schema+`.web_events WHERE run_id=$2 OR (run_id=$3 AND event_type='tool/result')) AND
 NOT EXISTS(SELECT FROM `+d.schema+`.web_business_allocations) AND
 (SELECT count(*) FROM `+d.schema+`.web_runs WHERE session_kind='business')=6`, chat, stopped.ID, stale.ID, hotel.ID).Scan(&recovered)
	if err != nil || !recovered {
		t.Fatal("wrong interruption, dispatch order, cancellation or lease state", err)
	}
	t.Log("crash recovery interrupted chat, resumed FIFO, denied stale selection, executed hotel once and released allocations")
}

func TestPostgresWebBusinessArchive(t *testing.T) {
	if os.Getenv("CLAW_WEB_PROCESS_TEST") != "1" || os.Getenv("CLAW_WEB_BROWSER_BIN") == "" {
		t.Skip("requires Web process and Chrome opt-in")
	}
	ctx := t.Context()
	d := postgresFixture(t)
	f := newWebProcessFixture(t, d, true)
	if err := changed(d.pool.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_business_grants
 (tenant_id,user_id,capability,resource_key,allowed,grant_version,resource_version,policy_version)
 VALUES ($1,$2,'expense','EXP-1001',true,1,'mock-materials-v1','mock-rules-v1')`, pgOwner.TenantID, pgOwner.UserID)); err != nil {
		t.Fatal(err)
	}
	start := func(archive bool) *outputProcess {
		f.runtime["business_archive"] = archive
		app := f.start()
		app.login(t, f.roots.State, 0)
		return app
	}
	app := start(true)
	s := f.businessBrowser(t, app, "expense", "")
	child := checkBusinessPair(t, d, app, s, "expense_precheck", 2)
	var head int64
	if err := d.pool.QueryRowContext(ctx, `SELECT head_seq FROM `+d.schema+`.web_sessions WHERE id=$1`, s.Session).Scan(&head); err != nil {
		t.Fatal(err)
	}
	age := func(sid string) {
		res, err := d.pool.ExecContext(ctx, `UPDATE `+d.schema+`.web_runs SET finished_at=clock_timestamp()-interval '25 hours' WHERE session_id=$1 AND status='succeeded'`, sid)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := res.RowsAffected(); n != 2 || err != nil {
			t.Fatal("incomplete pair")
		}
	}
	f.observeBusinessBrowser(t, app, "archive", s.Group, func() { age(s.Session) })
	offline := f.businessBrowser(t, app, "expense", "")
	checkBusinessPair(t, d, app, offline, "expense_precheck", 2)
	f.observeBusinessBrowser(t, app, "offline", offline.Group, func() {
		age(offline.Session)
		waitBusinessArchive(t, d, offline.Session, `SELECT archived_at IS NOT NULL FROM `+d.schema+`.web_business_budgets WHERE session_id=$1`)
	})
	base := "/api/v1/sessions/" + s.Session
	for _, path := range []string{"/events", "/stream"} {
		for _, cursor := range []int64{0, 2, head, head + 1} {
			want, code := 410, "evidence_expired"
			if cursor > head {
				want, code = 400, "cursor_out_of_range"
			}
			_, body := app.request(t, "GET", fmt.Sprintf("%s%s?after_seq=%d", base, path, cursor), "", want)
			var envelope struct{ Error struct{ Code string } }
			if json.Unmarshal(body, &envelope) != nil || envelope.Error.Code != code {
				t.Fatal("wrong history error code")
			}
		}
	}
	req, err := http.NewRequestWithContext(ctx, "GET", app.origin+base+"/stream?after_seq=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(app.cookie)
	req.Header.Set("Origin", app.origin)
	req.Header.Set("Last-Event-ID", fmt.Sprintf("%s:%d", s.Session, head+1))
	resp, err := app.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Fatal("Last-Event-ID lost priority", resp.StatusCode)
	}
	app.login(t, f.roots.State, 1)
	for _, path := range []string{"/events", "/stream"} {
		app.request(t, "GET", base+path, "", 404)
	}
	app.stop(t)
	app = start(false)
	f.businessBrowser(t, app, "archived", s.Group)
	businessDetail(t, app, child, "expense_precheck")
	for _, allowed := range []bool{false, true} {
		if err := changed(d.pool.ExecContext(ctx, `UPDATE `+d.schema+`.web_business_grants SET allowed=$1,grant_version=grant_version+1 WHERE tenant_id=$2 AND user_id=$3`, allowed, pgOwner.TenantID, pgOwner.UserID)); err != nil {
			t.Fatal(err)
		}
		businessDetail(t, app, child, "unavailable")
	}
	f.businessBrowser(t, app, "archived-denied", s.Group)
	app.stop(t)
	if err := changed(d.pool.ExecContext(ctx, `UPDATE `+d.schema+`.web_business_budgets SET purge_after=clock_timestamp() WHERE session_id=$1 AND archived_at IS NOT NULL`, s.Session)); err != nil {
		t.Fatal(err)
	}
	app = start(true)
	waitBusinessArchive(t, d, s.Session, `SELECT EXISTS(SELECT FROM `+d.schema+`.web_business_retired WHERE session_id=$1)
	 AND NOT EXISTS(SELECT FROM `+d.schema+`.web_business_results WHERE session_id=$1)`)
	for _, path := range []string{base + "/events", base + "/stream", base + "/runs", "/api/v1/runs/" + s.ID, "/api/v1/runs/" + child} {
		app.request(t, "GET", path, "", 404)
	}
	app.stop(t)
	t.Log("live and offline expiry, 410/400/404, restart with cleanup off, revoked card and retirement verified")
}

func waitBusinessArchive(t *testing.T, d *DB, sid, query string) {
	t.Helper()
	ctx := t.Context()
	deadline, stop := context.WithTimeout(ctx, 12*time.Second)
	defer stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		var ready bool
		err := d.pool.QueryRowContext(deadline, query, sid).Scan(&ready)
		if err != nil {
			t.Fatal(err)
		}
		if ready {
			return
		}
		select {
		case <-deadline.Done():
			t.Fatal("archive transition timed out")
		case <-tick.C:
		}
	}
}
