//go:build linux || darwin

package storage

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
)

func TestPostgresWebHotelBooking(t *testing.T) {
	if os.Getenv("CLAW_WEB_PROCESS_TEST") != "1" || os.Getenv("CLAW_WEB_BROWSER_BIN") == "" {
		t.Skip("requires explicit Web process and Chrome opt-in")
	}
	t.Run("lost_begin_ack", testBookingLostBeginACK)
	ctx := t.Context()
	d := postgresFixture(t)
	f := newWebProcessFixture(t, d, true)
	f.runtime["hotel_booking"] = true
	start := func() *outputProcess {
		app := f.start()
		app.login(t, f.roots.State, 0)
		return app
	}
	app := start()
	const prefix = "/api/v1/travel/hotel-bookings/"
	source := func(scenario string) (browserSubmission, string) {
		t.Helper()
		s := f.businessBrowser(t, app, scenario, "")
		return s, checkBusinessPair(t, d, app, s, "hotel_recommendation", 1)
	}
	type view struct {
		Status, Number string
		Ref            json.RawMessage
	}
	state := func(id, action, body, want string) view {
		t.Helper()
		method := "POST"
		if action == "" {
			method = "GET"
		}
		_, raw := app.request(t, method, prefix+id+action, body, 200)
		var v view
		if json.Unmarshal(raw, &v) != nil || v.Status != want || (v.Number != "") != (want == "mock_booked") {
			t.Fatalf("%s got %s want %s", action, v.Status, want)
		}
		for _, field := range []string{"intent", "offer_id", "capacity", "owner", "nightly_budget_fen", "metadata"} {
			if bytes.Contains(raw, []byte(field)) {
				t.Fatal("private booking field", field)
			}
		}
		return v
	}
	prepare := func(id string) string {
		t.Helper()
		state(id, "", "", "not_prepared")
		v := state(id, "/prepare", "{}", "awaiting_confirmation")
		if !bytes.Equal(v.Ref, state(id, "/prepare", "{}", v.Status).Ref) {
			t.Fatal("duplicate prepare changed reference")
		}
		body := string(v.Ref)
		app.request(t, "POST", prefix+id+"/submit", body, 409)
		var stale map[string]any
		if json.Unmarshal(v.Ref, &stale) != nil {
			t.Fatal("bad reference")
		}
		stale["version"] = 2
		bad, _ := json.Marshal(stale)
		app.request(t, "POST", prefix+id+"/confirm", string(bad), 409)
		state(id, "/confirm", body, "confirmed")
		state(id, "/confirm", body, "confirmed")
		return body
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := d.pool.ExecContext(ctx, query, args...); err != nil {
			t.Fatal("fixture operation failed", err)
		}
	}
	verify := func(id string, events, receipts int) {
		t.Helper()
		var ok bool
		err := d.pool.QueryRowContext(ctx, `SELECT jsonb_array_length(convert_from(metadata,'UTF8')::jsonb->'events')=$2
   AND (SELECT count(*) FROM `+d.schema+`.web_mock_receipts r WHERE r.intent_id=w.intent_id)=$3
   FROM `+d.schema+`.web_mock_workflows w WHERE run_id=$1`, id, events, receipts).Scan(&ok)
		if err != nil || !ok {
			t.Fatal("unexpected audit or supplier receipt count", err)
		}
	}
	s, id := source("booking")
	booked := state(id, "", "", "mock_booked")
	verify(id, 4, 1)
	app.login(t, f.roots.State, 1)
	app.request(t, "GET", prefix+id, "", 404)
	app.request(t, "POST", prefix+id+"/prepare", "{}", 404)
	app.request(t, "POST", prefix+id+"/submit", string(booked.Ref), 404)
	app.stop(t)
	app = start()
	f.businessBrowser(t, app, "booking-restored", s.Group)
	if state(id, "/submit", string(booked.Ref), "mock_booked").Number != booked.Number {
		t.Fatal("booking number changed on restart")
	}
	verify(id, 4, 1)

	_, concurrent := source("booking-source")
	body := prepare(concurrent)
	t.Run("simultaneous", func(t *testing.T) {
		for i := 0; i < 6; i++ {
			t.Run(fmt.Sprint(i), func(t *testing.T) {
				t.Parallel()
				_, raw := app.request(t, "POST", prefix+concurrent+"/submit", body, 200)
				var v view
				if json.Unmarshal(raw, &v) != nil || (v.Status != "submission_unknown" && v.Status != "mock_booked") {
					t.Fatal("bad concurrent response")
				}
			})
		}
	})
	state(concurrent, "", "", "mock_booked")
	verify(concurrent, 4, 1)

	// Reject new receipts only in this test's private schema. Removing the
	// fault must not give the same intent a second chance to send.
	_, missing := source("booking-source")
	ref := prepare(missing)
	exec(`ALTER TABLE ` + d.schema + `.web_mock_receipts ADD CONSTRAINT fixture_no_insert CHECK(false) NOT VALID`)
	app.request(t, "POST", prefix+missing+"/submit", ref, 503)
	exec(`ALTER TABLE ` + d.schema + `.web_mock_receipts DROP CONSTRAINT fixture_no_insert`)
	state(missing, "/submit", ref, "submission_unknown")
	state(missing, "/reconcile", ref, "submission_unknown")
	verify(missing, 3, 0)

	// Keep one hotel recommendation unprepared. An archived recommendation
	// must still be readable without treating its tombstone as corruption.
	unpreparedRound, unprepared := source("booking-source")
	state(unprepared, "", "", "not_prepared")
	// Simulate the offer's normal one-hour expiry without waiting. The public
	// projection and the private preparation snapshot must still agree.
	exec(`UPDATE `+d.schema+`.web_business_results SET
	 result=convert_to(jsonb_set(convert_from(result,'UTF8')::jsonb,'{data,expires_at}',to_jsonb(statement_timestamp()-interval '1 minute'))::text,'UTF8'),
	 preparation_v1=convert_to(jsonb_set(convert_from(preparation_v1,'UTF8')::jsonb,'{offer,expires_at}',to_jsonb(statement_timestamp()-interval '1 minute'))::text,'UTF8')
	 WHERE run_id=$1`, unprepared)
	// The supplier commits, but the local completion cannot commit. Restart
	// with archival enabled and retire the source before applying the receipt.
	round, unknown := source("booking-source")
	ref = prepare(unknown)
	exec(`ALTER TABLE ` + d.schema + `.web_mock_workflows ADD CONSTRAINT fixture_block_completion CHECK(status<>'mock_booked') NOT VALID`)
	app.request(t, "POST", prefix+unknown+"/submit", ref, 503)
	verify(unknown, 3, 1)
	app.stop(t)
	exec(`ALTER TABLE ` + d.schema + `.web_mock_workflows DROP CONSTRAINT fixture_block_completion`)
	exec(`UPDATE `+d.schema+`.web_runs SET finished_at=clock_timestamp()-interval '25 hours' WHERE session_id IN ($1,$2)`, round.Session, unpreparedRound.Session)
	f.runtime["business_archive"] = true
	app = start()
	waitBusinessArchive(t, d, unpreparedRound.Session, `SELECT archived_at IS NOT NULL FROM `+d.schema+`.web_business_budgets WHERE session_id=$1`)
	state(unprepared, "", "", "not_prepared")
	_, raw := app.request(t, "POST", prefix+unprepared+"/prepare", "{}", 409)
	var conflict struct{ Error struct{ Code string } }
	if json.Unmarshal(raw, &conflict) != nil || conflict.Error.Code != "booking_conflict" {
		t.Fatal("expired archived offer must return booking_conflict")
	}
	state(unprepared, "", "", "not_prepared")
	state(unknown, "", "", "submission_unknown")
	state(unknown, "/submit", ref, "submission_unknown")
	waitBusinessArchive(t, d, round.Session, `SELECT archived_at IS NOT NULL FROM `+d.schema+`.web_business_budgets WHERE session_id=$1`)
	exec(`UPDATE `+d.schema+`.web_business_budgets SET purge_after=clock_timestamp() WHERE session_id=$1`, round.Session)
	waitBusinessArchive(t, d, round.Session, `SELECT EXISTS(SELECT FROM `+d.schema+`.web_business_retired WHERE session_id=$1)`)
	app.request(t, "GET", "/api/v1/runs/"+unknown, "", 404)
	exec(`UPDATE `+d.schema+`.web_mock_receipts SET payload=convert_to('{}','UTF8') WHERE intent_id=(SELECT intent_id FROM `+d.schema+`.web_mock_workflows WHERE run_id=$1)`, unknown)
	state(unknown, "/reconcile", ref, "submission_unknown")
	exec(`UPDATE `+d.schema+`.web_mock_receipts r SET payload=w.payload FROM `+d.schema+`.web_mock_workflows w WHERE r.intent_id=w.intent_id AND w.run_id=$1`, unknown)
	state(unknown, "", "", "submission_unknown")
	v := state(unknown, "/reconcile", ref, "mock_booked")
	if state(unknown, "/reconcile", ref, "mock_booked").Number != v.Number {
		t.Fatal("reconciliation changed receipt")
	}
	verify(unknown, 4, 1)
	verify(missing, 3, 0)
	app.stop(t)
}

// The driver loses the ACK after the first commit. Even the original request
// must not deliver its in-memory receipt without that acknowledgement.
func testBookingLostBeginACK(t *testing.T) {
	ctx := t.Context()
	d := postgresFixture(t)
	permit, _ := startedFixture(t, d)
	req := MockRequest{Owner: pgOwner, RunID: "r_booking_ack", Capability: "fixture", Action: "submit"}
	_, err := d.pool.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_mock_workflows
		(run_id,deployment_id,tenant_id,user_id,capability,workflow_id,payload,metadata,status,intent_id)
		VALUES ($1,'fixture-deployment',$2,$3,$4,'booking','{}','{}','confirmed','original')`, req.RunID, pgOwner.TenantID, pgOwner.UserID, req.Capability)
	if err != nil {
		t.Fatal(err)
	}
	err = withLostBusinessACK(t, d).MockWorkflow(ctx, permit, req, func(w *MockWorkflow) (bool, json.RawMessage, error) {
		if w.Status != "confirmed" {
			t.Fatal("expected confirmed booking")
		}
		w.Status = "submission_unknown"
		return true, json.RawMessage(`{"number":"fixture"}`), nil
	})
	if !errors.Is(err, errLostBusinessACK) {
		t.Fatal("expected lost submission ACK", err)
	}
	for _, action := range []string{"get", "submit", "reconcile"} {
		req.Action = action
		err = d.MockWorkflow(ctx, permit, req, func(w *MockWorkflow) (bool, json.RawMessage, error) {
			if w.Status != "submission_unknown" || w.Intent != "original" || len(w.Receipt) != 0 {
				t.Fatalf("%s did not preserve the unknown intent", action)
			}
			return false, nil, nil
		})
		if err != nil {
			t.Fatal(action, err)
		}
	}
	var receipts int
	if err = d.pool.QueryRowContext(ctx, `SELECT count(*) FROM `+d.schema+`.web_mock_receipts`).Scan(&receipts); err != nil || receipts != 0 {
		t.Fatal("unexpected delivery after lost submission ACK", receipts, err)
	}
}
