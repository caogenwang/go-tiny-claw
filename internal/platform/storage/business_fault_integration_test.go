//go:build linux || darwin

package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

// Supply a committed interval and a trusted candidate at the storage boundary.
// The browser suite separately exercises the actual verifier and tool receipts.
func appendBusinessEnding(t *testing.T, d *DB, c *ClaimedRun) int64 {
	t.Helper()
	ctx := t.Context()
	store, err := d.OpenEventStore(ctx, c.Owner, c.SessionID, &c.Binding)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	}()
	seq := c.BeforeSeq
	for _, v := range []struct {
		typ  string
		data any
	}{
		{session.TypeAssistantMessage, session.AssistantMessage{Phase: "action", Content: "fixture"}},
		{session.TypeTurnEnd, session.TurnEnd{Turn: 1, Reason: "model_stopped"}},
		{session.TypeSessionEnd, session.SessionEnd{Reason: "model_stopped"}},
	} {
		seq, err = store.Append(ctx, seq, v.typ, v.data)
		if err != nil {
			t.Fatal(err)
		}
	}
	return seq
}

// Wait for a specific blocker chain, not a scheduling delay. The second
// operation must be waiting on the first before the test releases its lock.
func waitBusinessBlocker(t *testing.T, d *DB, pid int) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	for {
		var waiter int
		err := d.pool.QueryRowContext(ctx, `SELECT pid FROM pg_stat_activity WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid)) LIMIT 1`, pid).Scan(&waiter)
		if err == nil {
			return waiter
		}
		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("missing database lock waiter", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Report an ambiguous commit at the driver boundary only after PostgreSQL
// actually commits. No production hooks, SQL retries or connection disruption.
var errLostBusinessACK = errors.New("test: commit acknowledgement lost")

type lostACKConnector struct{ driver.Connector }
type lostACKConn struct{ driver.Conn }
type lostACKTx struct{ driver.Tx }

func (c lostACKConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return lostACKConn{conn}, nil
}
func (c lostACKConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return lostACKTx{tx}, nil
}
func (c lostACKConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
}
func (c lostACKConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, args)
}
func (tx lostACKTx) Commit() error {
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	return errLostBusinessACK
}
func withLostBusinessACK(t *testing.T, d *DB) *DB {
	t.Helper()
	conn, err := d.pool.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var connector driver.Connector
	if err := conn.Raw(func(raw any) error {
		connector = stdlib.GetConnector(*raw.(*stdlib.Conn).Conn().Config())
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	pool := sql.OpenDB(lostACKConnector{connector})
	t.Cleanup(func() { pool.Close() })
	return &DB{pool: pool, schema: d.schema, timeout: d.timeout}
}

func TestPostgresBusinessPublicationFaults(t *testing.T) {
	for _, mode := range []string{"revoke_after_claim", "revoke_at_publish", "child_revoke_at_publish", "policy_at_publish", "resource_at_publish", "cancel_first", "derive_first", "rollback", "lost_commit_ack"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			d := postgresFixture(t)
			permit, root := startedFixture(t, d)
			const key, model = "business_fault_key_01", "fixture-model"
			g := BusinessGrant{Capability: "receipt", ResourceKey: "case.1", GrantVersion: 1, ResourceVersion: "v1", PolicyVersion: "p1"}
			if err := changed(d.pool.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_business_grants (tenant_id,user_id,capability,resource_key,allowed,grant_version,resource_version,policy_version) VALUES ($1,$2,$3,$4,true,1,'v1','p1')`, pgOwner.TenantID, pgOwner.UserID, g.Capability, g.ResourceKey)); err != nil {
				t.Fatal(err)
			}
			s, err := d.CreateBusinessSession(ctx, permit, pgOwner, key, "", root, model)
			if err != nil {
				t.Fatal(err)
			}
			accept := func() (AcceptedRun, error) {
				return d.AcceptBusinessRun(ctx, permit, pgOwner, s.ID, key, "fixture", g.Reference(pgOwner), "", model, fixtureQueueLimits)
			}
			a, err := accept()
			if err != nil {
				t.Fatal(err)
			}
			claim := func() *ClaimedRun {
				c, err := d.ClaimNextWithBusiness(ctx, permit, ExecutionLimits{2, 2})
				if err != nil || c == nil || c.Business == nil || !c.Business.Authorized || c.Business.Grant != g {
					t.Fatal("expected current grant", err)
				}
				return c
			}
			c := claim()
			candidate := &BusinessCandidate{Capability: g.Capability, CapabilityVersion: 1, Kind: "routed", ChildPrompt: "read fixture", Binding: g.Binding()}
			evidence := run.CompletionEvidence{ExecutorStopped: true, CloseConfirmed: true}
			if mode == "child_revoke_at_publish" {
				if _, err := d.FinalizeBusinessRun(ctx, permit, *c, evidence, appendBusinessEnding(t, d, c), candidate); err != nil {
					t.Fatal(err)
				}
				if err := d.ReleaseBusinessAllocation(ctx, permit, *c); err != nil {
					t.Fatal(err)
				}
				c = claim()
				candidate = &BusinessCandidate{Capability: g.Capability, CapabilityVersion: 1, Kind: "receipt_result", Data: json.RawMessage(`{"mock":true}`)}
				candidate.Preparation = json.RawMessage(`{"private":true}`)
			}
			const revoke = ` SET allowed=false,grant_version=grant_version+1`
			if mode == "revoke_after_claim" {
				if err := changed(d.pool.ExecContext(ctx, `UPDATE `+d.schema+`.web_business_grants`+revoke)); err != nil {
					t.Fatal(err)
				}
				if current, err := d.BusinessGrantCurrent(ctx, c.Owner, g); err != nil || current {
					t.Fatal("tool read still authorized", err)
				}
			}
			end := appendBusinessEnding(t, d, c)
			finish := func(db *DB) error {
				_, err := db.FinalizeBusinessRun(ctx, permit, *c, evidence, end, candidate)
				return err
			}
			rid := c.Binding.RunID
			reason := "authorization_changed"
			switch mode {
			case "rollback":
				// Fail the result insert after both terminal update and child insert.
				if _, err := d.pool.ExecContext(ctx, `ALTER TABLE `+d.schema+`.web_business_results ADD CONSTRAINT fixture_reject CHECK(false)`); err != nil {
					t.Fatal(err)
				}
				var rejected *pgconn.PgError
				if err := finish(d); !errors.As(err, &rejected) || rejected.ConstraintName != "fixture_reject" {
					t.Fatal("expected result insert failure", err)
				}
				var intact bool
				err := d.pool.QueryRowContext(ctx, `SELECT status='running' AND end_seq=$2
					AND NOT EXISTS(SELECT FROM `+d.schema+`.web_runs WHERE parent_run_id=$1)
					AND NOT EXISTS(SELECT FROM `+d.schema+`.web_business_results)
					AND EXISTS(SELECT FROM `+d.schema+`.web_business_allocations WHERE run_id=$1)
					FROM `+d.schema+`.web_runs WHERE id=$1`, rid, end).Scan(&intact)
				if err != nil || !intact {
					t.Fatal("partial commit", err)
				}
				return
			case "lost_commit_ack":
				if err := finish(withLostBusinessACK(t, d)); !errors.Is(err, errLostBusinessACK) {
					t.Fatal("no ambiguous commit", err)
				}
				replay, err := accept()
				if err != nil || !replay.Replayed || replay.RunID != a.RunID {
					t.Fatal("recreated committed route", err)
				}
				if next, err := d.ClaimNextWithBusiness(ctx, permit, ExecutionLimits{2, 2}); err != nil || next != nil {
					t.Fatal("child crossed unconfirmed lease", err)
				}
				if err := permit.Close(); err != nil {
					t.Fatal(err)
				}
				next, err := scheduler.Acquire(root, "fixture-deployment", "fixture-machine")
				if err != nil {
					t.Fatal(err)
				}
				defer next.Close()
				if err := d.StartInstance(ctx, next); err != nil {
					t.Fatal(err)
				}
				if err := d.BusinessStartup(ctx, next, root, model, true); !errors.Is(err, workspace.ErrReconcile) {
					t.Fatal("unconfirmed lease not retained", err)
				}
				reason = ""
			case "revoke_after_claim":
				if err := finish(d); err != nil {
					t.Fatal(err)
				}
			default:
				tx, err := d.pool.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				var pid int
				table := "web_business_grants"
				if mode == "cancel_first" {
					table = "web_sessions"
					reason = "canceled"
				}
				if err := tx.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM `+d.schema+`.`+table+` FOR UPDATE`).Scan(&pid); err != nil {
					t.Fatal(err)
				}
				cancel := func() error { _, err := d.CancelRun(ctx, c.Owner, rid); return err }
				finalize := func() error { return finish(d) }
				first, second := finalize, cancel
				if mode == "cancel_first" {
					first, second = cancel, finalize
				}
				done := make(chan error, 2)
				go func() { done <- first() }()
				waiter := waitBusinessBlocker(t, d, pid)
				n := 1
				if mode == "derive_first" || mode == "cancel_first" {
					n++
					if mode == "derive_first" {
						reason = ""
					}
					go func() { done <- second() }()
					waitBusinessBlocker(t, d, waiter)
				} else {
					change := revoke
					if mode == "policy_at_publish" {
						change = ` SET policy_version='p2',grant_version=grant_version+1`
					}
					if mode == "resource_at_publish" {
						change = ` SET resource_version='v2',grant_version=grant_version+1`
					}
					if err := changed(tx.ExecContext(ctx, `UPDATE `+d.schema+`.web_business_grants`+change)); err != nil {
						t.Fatal(err)
					}
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				for range n {
					if err := <-done; err != nil {
						t.Fatal(err)
					}
				}
			}
			snap, res, err := d.GetRunDetail(ctx, c.Owner, rid)
			if err != nil || snap.Status != run.Succeeded || res == nil {
				t.Fatal("missing durable outcome", err)
			}
			// A live grant check on GET can mask an incorrectly persisted projection.
			var stored []byte
			want, err := json.Marshal(res)
			if err != nil {
				t.Fatal(err)
			}
			if err := d.pool.QueryRowContext(ctx, `SELECT result FROM `+d.schema+`.web_business_results WHERE run_id=$1 AND preparation_v1 IS NULL`, rid).Scan(&stored); err != nil || string(stored) != string(want) {
				t.Fatal("persisted projection differs from public outcome", err)
			}
			var children int
			if err := d.pool.QueryRowContext(ctx, `SELECT count(*) FROM `+d.schema+`.web_runs WHERE parent_run_id=$1`, rid).Scan(&children); err != nil {
				t.Fatal(err)
			}
			if reason != "" {
				if res.Kind != "unavailable" || string(res.Data) != string(unavailableBusiness(reason).Data) || children != 0 {
					t.Fatal("revocation/cancellation published a result or child", res.Kind, children)
				}
			} else {
				var data struct {
					ID string `json:"child_run_id"`
				}
				if res.Kind != "routed" || children != 1 || json.Unmarshal(res.Data, &data) != nil {
					t.Fatal("lost or duplicate child")
				}
				child, err := d.GetRun(ctx, c.Owner, data.ID)
				if err != nil || child.Status != run.Queued {
					t.Fatal("child not queued", err)
				}
				if mode == "derive_first" {
					if snap, err := d.CancelRun(ctx, c.Owner, data.ID); err != nil || snap.Status != run.Canceled {
						t.Fatal("cannot cancel child", err)
					}
				}
			}
		})
	}
}
