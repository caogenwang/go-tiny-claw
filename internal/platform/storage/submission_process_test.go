//go:build linux || darwin

package storage

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
)

func TestPostgresWebExpenseSubmission(t *testing.T) {
	if os.Getenv("CLAW_WEB_PROCESS_TEST") != "1" || os.Getenv("CLAW_WEB_BROWSER_BIN") == "" {
		t.Skip("requires explicit Web process and Chrome opt-in")
	}
	for _, mode := range []string{"success", "completion_failure", "revoked_before_delivery", "missing_receipt", "archived_first_prepare"} {
		t.Run(mode, func(t *testing.T) { testExpenseSubmission(t, mode) })
	}
}

func testExpenseSubmission(t *testing.T, mode string) {
	ctx := t.Context()
	d := postgresFixture(t)
	f := newWebProcessFixture(t, d, true)
	f.runtime["expense_submission"] = true
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := d.pool.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO `+d.schema+`.web_business_grants
 (tenant_id,user_id,capability,resource_key,allowed,grant_version,resource_version,policy_version)
 VALUES ($1,$2,'expense','EXP-1001',true,1,'mock-materials-v1','mock-rules-v1')`, pgOwner.TenantID, pgOwner.UserID)
	start := func() *outputProcess {
		app := f.start()
		app.login(t, f.roots.State, 0)
		return app
	}
	app := start()
	const prefix = "/api/v1/travel/expense-submissions/"
	source := func(scenario string) (browserSubmission, string) {
		t.Helper()
		s := f.businessBrowser(t, app, scenario, "")
		return s, prefix + checkBusinessPair(t, d, app, s, "expense_precheck", 2)
	}
	type view struct {
		Status, Number string
		Ref            json.RawMessage
		Amount         struct {
			Fen      int
			Currency string
		}
		Approval struct{ Number string }
	}
	readState := func(t *testing.T, url, action, body, want string) view {
		t.Helper()
		method := "POST"
		if action == "" {
			method = "GET"
		}
		_, raw := app.request(t, method, url+action, body, 200)
		var v view
		if json.Unmarshal(raw, &v) != nil || v.Status != want || (v.Number != "") != (want == "mock_submitted") {
			t.Fatalf("%s got %s, want %s", action, v.Status, want)
		}
		if want != "not_prepared" && (v.Amount.Fen != 128560 || v.Amount.Currency != "CNY" || v.Approval.Number != "TR-4107" || len(v.Ref) == 0) {
			t.Fatal("wrong frozen evidence")
		}
		for _, private := range []string{"EXP-1001", "mock-materials", "mock-rules", "intent", "grant", "metadata"} {
			if bytes.Contains(raw, []byte(private)) {
				t.Fatal("private field", private)
			}
		}
		return v
	}
	state := func(url, action, body, want string) view {
		t.Helper()
		return readState(t, url, action, body, want)
	}
	prepare := func(url string) string {
		t.Helper()
		state(url, "", "", "not_prepared")
		ref := string(state(url, "/prepare", "{}", "awaiting_confirmation").Ref)
		if string(state(url, "/prepare", "{}", "awaiting_confirmation").Ref) != ref {
			t.Fatal("prepare changed ref")
		}
		app.request(t, "POST", url+"/submit", ref, 409)
		state(url, "/confirm", ref, "confirmed")
		state(url, "/confirm", ref, "confirmed")
		return ref
	}
	verify := func(status string, receipts int) {
		t.Helper()
		var ok bool
		err := d.pool.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM `+d.schema+`.web_mock_submission_keys)=1
   AND (SELECT count(*) FROM `+d.schema+`.web_mock_receipts)=$1 AND
   (SELECT count(*) FROM `+d.schema+`.web_mock_workflows WHERE status=$2 AND grant_binding IS NOT NULL)=1`, receipts, status).Scan(&ok)
		if err != nil || !ok {
			t.Fatal("unexpected submission, key or receipt count", err)
		}
	}
	deny := func(url, ref string) {
		t.Helper()
		app.request(t, "GET", url, "", 404)
		app.request(t, "POST", url+"/prepare", "{}", 404)
		for _, action := range []string{"confirm", "submit", "reconcile"} {
			app.request(t, "POST", url+"/"+action, ref, 404)
		}
	}
	if mode == "success" {
		s, url := source("submission")
		completed := state(url, "", "", "mock_submitted")
		ref := string(completed.Ref)
		app.login(t, f.roots.State, 1)
		deny(url, ref)
		app.stop(t)
		app = start()
		f.businessBrowser(t, app, "submission-restored", s.Group)
		if state(url, "/submit", ref, "mock_submitted").Number != completed.Number {
			t.Fatal("changed receipt")
		}
		for _, change := range []string{"resource_version='mock-materials-v2'", "resource_version='mock-materials-v1',policy_version='mock-rules-v2'", "policy_version='mock-rules-v1',allowed=false", "allowed=true"} {
			exec(`UPDATE ` + d.schema + `.web_business_grants SET grant_version=grant_version+1,` + change)
			deny(url, ref)
		}
		f.businessBrowser(t, app, "denied", s.Group)
		_, again := source("submission-source")
		second := prepare(again)
		app.request(t, "POST", again+"/submit", second, 409)
		state(again, "", "", "confirmed")
		verify("mock_submitted", 1)
		app.stop(t)
		return
	}
	s, url := source("submission-source")
	if mode == "archived_first_prepare" {
		const base = "/api/v1/travel/expense-submissions/"
		child := strings.TrimPrefix(url, base)
		_, oldURL := source("submission-source")
		oldChild := strings.TrimPrefix(oldURL, base)
		// A missing live binding is corruption, not an archived tombstone.
		var binding []byte
		if err := d.pool.QueryRowContext(ctx, `SELECT business_binding FROM `+d.schema+`.web_runs WHERE id=$1`, child).Scan(&binding); err != nil || len(binding) == 0 {
			t.Fatal("missing original binding", err)
		}
		exec(`UPDATE `+d.schema+`.web_runs SET business_binding=''::bytea WHERE id=$1`, child)
		app.request(t, "GET", url, "", 500)
		app.request(t, "POST", url+"/prepare", "{}", 500)
		exec(`UPDATE `+d.schema+`.web_runs SET business_binding=$1 WHERE id=$2`, binding, child)
		app.stop(t)
		exec(`UPDATE ` + d.schema + `.web_runs SET finished_at=clock_timestamp()-interval '25 hours'`)
		f.runtime["business_archive"] = true
		app = start()
		for _, rid := range []string{child, oldChild} {
			waitBusinessArchive(t, d, rid, `SELECT b.archived_at IS NOT NULL AND octet_length(r.business_binding)=0
			 AND EXISTS (SELECT FROM `+d.schema+`.web_business_results x WHERE x.run_id=r.id AND x.preparation_v1 IS NOT NULL)
			 FROM `+d.schema+`.web_runs r JOIN `+d.schema+`.web_business_budgets b USING(session_id) WHERE r.id=$1`)
		}
		businessDetail(t, app, child, "expense_precheck")
		app.request(t, "GET", "/api/v1/sessions/"+s.Session+"/events", "", 410)
		app.login(t, f.roots.State, 1)
		app.request(t, "GET", url, "", 404)
		app.request(t, "POST", url+"/prepare", "{}", 404)
		app.login(t, f.roots.State, 0)
		state(url, "", "", "not_prepared")
		var refs [2]string
		t.Run("concurrent_first_prepare", func(t *testing.T) {
			for i := range refs {
				t.Run(fmt.Sprint(i), func(t *testing.T) {
					t.Parallel()
					refs[i] = string(readState(t, url, "/prepare", "{}", "awaiting_confirmation").Ref)
				})
			}
		})
		if refs[0] == "" || refs[0] != refs[1] || refs[0] != string(state(url, "", "", "awaiting_confirmation").Ref) {
			t.Fatal("concurrent prepare must share the frozen reference")
		}
		for _, allowed := range []bool{false, true} {
			exec(`UPDATE `+d.schema+`.web_business_grants SET allowed=$1,grant_version=grant_version+1`, allowed)
			for _, endpoint := range []string{url, oldURL} {
				app.request(t, "GET", endpoint, "", 404)
				app.request(t, "POST", endpoint+"/prepare", "{}", 404)
			}
		}
		var untouched bool
		if err := d.pool.QueryRowContext(ctx, `SELECT
		 (SELECT count(*) FROM `+d.schema+`.web_mock_workflows WHERE run_id=$1 AND status='awaiting_confirmation' AND intent_id IS NULL)=1
		 AND (SELECT count(*) FROM `+d.schema+`.web_mock_workflows)=1
		 AND NOT EXISTS (SELECT FROM `+d.schema+`.web_mock_receipts)
		 AND NOT EXISTS (SELECT FROM `+d.schema+`.web_mock_submission_keys)`, child).Scan(&untouched); err != nil || !untouched {
			t.Fatal("unexpected workflow creation, intent, receipt or send key", err)
		}
		app.stop(t)
		return
	}
	ref := prepare(url)
	switch mode {
	case "revoked_before_delivery":
		// Change the grant in the same commit as Begin, at the boundary before delivery.
		exec(`CREATE FUNCTION ` + d.schema + `.fixture_revoke() RETURNS trigger LANGUAGE plpgsql AS $$
    BEGIN UPDATE ` + d.schema + `.web_business_grants SET allowed=false,grant_version=grant_version+1; RETURN NEW; END $$;
    CREATE TRIGGER fixture_revoke AFTER UPDATE ON ` + d.schema + `.web_mock_workflows
    FOR EACH ROW WHEN (NEW.status='submission_unknown') EXECUTE FUNCTION ` + d.schema + `.fixture_revoke()`)
		app.request(t, "POST", url+"/submit", ref, 404)
		deny(url, ref)
		exec(`UPDATE ` + d.schema + `.web_business_grants SET allowed=true,grant_version=grant_version+1`)
		deny(url, ref)
		verify("submission_unknown", 0)
	case "missing_receipt":
		exec(`ALTER TABLE ` + d.schema + `.web_mock_receipts ADD CONSTRAINT fixture_no_insert CHECK(false) NOT VALID`)
		app.request(t, "POST", url+"/submit", ref, 503)
		exec(`ALTER TABLE ` + d.schema + `.web_mock_receipts DROP CONSTRAINT fixture_no_insert`)
		app.stop(t)
		f.runtime["business_archive"] = true
		exec(`UPDATE `+d.schema+`.web_runs SET finished_at=clock_timestamp()-interval '25 hours' WHERE session_id=$1`, s.Session)
		app = start()
		waitBusinessArchive(t, d, s.Session, `SELECT archived_at IS NOT NULL FROM `+d.schema+`.web_business_budgets WHERE session_id=$1`)
		exec(`UPDATE `+d.schema+`.web_business_budgets SET purge_after=clock_timestamp() WHERE session_id=$1`, s.Session)
		waitBusinessArchive(t, d, s.Session, `SELECT EXISTS(SELECT FROM `+d.schema+`.web_business_retired WHERE session_id=$1)`)
		state(url, "/submit", ref, "submission_unknown")
		state(url, "/reconcile", ref, "submission_unknown")
		exec(`UPDATE ` + d.schema + `.web_business_grants SET allowed=false,grant_version=grant_version+1`)
		deny(url, ref)
		verify("submission_unknown", 0)
	case "completion_failure":
		_, other := source("submission-source")
		second := prepare(other)
		exec(`ALTER TABLE ` + d.schema + `.web_mock_workflows ADD CONSTRAINT fixture_block CHECK(status<>'mock_submitted') NOT VALID`)
		var codes [6]int
		t.Run("simultaneous", func(t *testing.T) {
			for i := range 6 {
				t.Run(fmt.Sprint(i), func(t *testing.T) {
					t.Parallel()
					req, err := http.NewRequestWithContext(t.Context(), "POST", app.origin+[]string{url, other}[i%2]+"/submit", strings.NewReader([]string{ref, second}[i%2]))
					if err != nil {
						t.Fatal(err)
					}
					req.AddCookie(app.cookie)
					req.Header.Set("Origin", app.origin)
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("X-CSRF-Token", app.csrf)
					resp, err := app.client.Do(req)
					if err != nil {
						t.Fatal(err)
					}
					defer resp.Body.Close()
					raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
					if err != nil || (resp.StatusCode == 200 && !bytes.Contains(raw, []byte("submission_unknown"))) || (resp.StatusCode == 409 && !bytes.Contains(raw, []byte("submission_conflict"))) {
						t.Fatal("unexpected response")
					}
					codes[i] = resp.StatusCode
				})
			}
		})
		counts := map[int]int{}
		for _, code := range codes {
			counts[code]++
		}
		if counts[503] != 1 || counts[200] != 2 || counts[409] != 3 {
			t.Fatal("unexpected concurrent results", codes)
		}
		for i := 2; i < len(codes); i++ {
			if (codes[i] == 409) != (codes[i%2] == 409) {
				t.Fatal("split winner", codes)
			}
		}
		verify("submission_unknown", 1)
		app.stop(t)
		exec(`ALTER TABLE ` + d.schema + `.web_mock_workflows DROP CONSTRAINT fixture_block`)
		app = start()
		var winner string
		if err := d.pool.QueryRowContext(ctx, `SELECT run_id FROM `+d.schema+`.web_mock_workflows WHERE status='submission_unknown'`).Scan(&winner); err != nil {
			t.Fatal(err)
		}
		if prefix+winner == other {
			url, other, ref, second = other, url, second, ref
		}
		app.request(t, "POST", other+"/submit", second, 409)
		state(url, "", "", "submission_unknown")
		state(url, "/submit", ref, "submission_unknown")
		exec(`UPDATE ` + d.schema + `.web_mock_receipts SET payload=convert_to('{}','UTF8')`)
		state(url, "/reconcile", ref, "submission_unknown")
		exec(`UPDATE ` + d.schema + `.web_mock_receipts r SET payload=w.payload FROM ` + d.schema + `.web_mock_workflows w WHERE r.intent_id=w.intent_id`)
		state(url, "", "", "submission_unknown")
		var group string
		if err := d.pool.QueryRowContext(ctx, `SELECT s.conversation_id FROM `+d.schema+`.web_sessions s JOIN `+d.schema+`.web_runs r ON r.session_id=s.id WHERE r.id=$1`, winner).Scan(&group); err != nil {
			t.Fatal(err)
		}
		f.businessBrowser(t, app, "submission-reconcile", group)
		state(url, "/reconcile", ref, "mock_submitted")
		verify("mock_submitted", 1)
	}
	app.stop(t)
}
