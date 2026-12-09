//go:build linux || darwin

package storage

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/eventstream"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

type observedListener struct {
	ready chan uint32
	hints chan string
	done  chan struct{}
	stop  context.CancelFunc
}

func observeListener(t *testing.T, d *DB, wake func(string), resync func()) *observedListener {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	l := &observedListener{make(chan uint32, 8), make(chan string, 64), make(chan struct{}), cancel}
	go func() {
		defer close(l.done)
		d.listenReplay(ctx, func(s string) {
			if wake != nil {
				wake(s)
			}
			select {
			case l.hints <- s:
			case <-ctx.Done():
			}
		}, func(pid uint32) {
			if resync != nil {
				resync()
			}
			select {
			case l.ready <- pid:
			case <-ctx.Done():
			}
		})
	}()
	t.Cleanup(func() {
		l.stop()
		select {
		case <-l.done:
		case <-time.After(6 * time.Second):
			t.Error("listener did not join")
		}
	})
	return l
}

func receive[T any](t *testing.T, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(6 * time.Second):
		t.Fatal("timed out waiting for listener")
		var zero T
		return zero
	}
}

func TestPostgresReplayNotifications(t *testing.T) {
	d := postgresFixture(t)
	permit, _ := startedFixture(t, d)
	ctx := context.Background()
	listener := observeListener(t, d, nil, nil)
	receive(t, listener.ready)
	_, ws, _, _ := createPGSession(t, d)
	sid := ws.Journal.ID
	want := func(value string) {
		t.Helper()
		if got := receive(t, listener.hints); got != value {
			t.Fatal("unexpected session hint")
		}
	}
	want(sid) // creation writes only session/start, no run
	a := acceptFixture(t, d, permit, pgOwner, sid, strings.Repeat("q", 16))
	want(sid) // no content event
	if _, err := d.CancelRun(ctx, pgOwner, a.RunID); err != nil {
		t.Fatal(err)
	}
	want(sid) // version-only wake
	b := boundRun(t, d, sid, "r_notify_fixture")
	want(sid)
	store, err := d.OpenEventStore(ctx, pgOwner, sid, &b)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.Append(ctx, 1, session.TypeUserMessage, session.UserMessage{Content: "private test body"}); err != nil {
		t.Fatal(err)
	}
	want(sid) // event and version in one commit yield ONE hint
	tx, err := d.pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `UPDATE `+d.schema+`.web_runs SET version=version+1 WHERE id=$1`, b.RunID); err != nil {
		t.Fatal(err)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	// Commit an ordered marker; no sleeps/negative timeout to infer rollback.
	const marker = "s_fixture_marker"
	for _, q := range []struct{ channel, payload string }{{d.replayChannel() + "_other", sid}, {d.replayChannel(), "not a session ID"}, {d.replayChannel(), marker}} {
		if _, err := d.pool.ExecContext(ctx, `SELECT pg_notify($1,$2)`, q.channel, q.payload); err != nil {
			t.Fatal(err)
		}
	}
	want(marker)
	listener.stop()
	<-listener.done
	if d.pool.Stats().InUse != 0 {
		t.Fatal("listener retained a pool slot")
	}
}

func TestPostgresReplayReconnectAndCatchUp(t *testing.T) {
	d := postgresFixture(t)
	_, ws, _, _ := createPGSession(t, d)
	sid := ws.Journal.ID
	b := boundRun(t, d, sid, "r_reconnect_fixture")
	store, err := d.OpenEventStore(context.Background(), pgOwner, sid, &b)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	// Only this test listener borrows this pool. Expire its first server session
	// using a session-local setting, never stop a database or terminate other PIDs.
	pool, err := OpenPool(ctx, os.Getenv("CLAW_POSTGRES_TEST_DSN_FILE"), nil)
	if err != nil {
		t.Fatal("test listener pool unavailable")
	}
	t.Cleanup(func() { pool.Close() })
	pool.SetMaxOpenConns(1)
	if _, err := pool.ExecContext(ctx, `SET idle_session_timeout = '1s'`); err != nil {
		t.Fatal(err)
	}
	ld := &DB{pool: pool, schema: d.schema, timeout: d.timeout}
	h := eventstream.New(d.HistoryPage) // empty-workspace fixture; no HTTP delivery
	t.Cleanup(func() { <-h.Close() })
	l := observeListener(t, ld, h.Wake, h.WakeAll)
	first := receive(t, l.ready)
	sub, err := h.Subscribe(pgOwner, sid, 1)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := sub.Next(ctx); err != nil || v.Len() != 0 {
		t.Fatal("idle cursor", err)
	}
	// Queue for the only slot. It is granted only after the listener's physical
	// session has gone away; holding it makes the notification gap deterministic.
	gate, err := pool.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	appendEvent := func(after int64) {
		t.Helper()
		if _, err := store.Append(ctx, after, session.TypeUserMessage, session.UserMessage{Content: "fixture"}); err != nil {
			t.Fatal(err)
		}
	}
	appendEvent(1)
	if v, err := sub.Next(ctx); err != nil || v.Len() != 1 || v.Frame(0).Seq != 2 {
		t.Fatal("missed commit not recovered by polling", err)
	}
	if err := gate.Close(); err != nil {
		t.Fatal(err)
	}
	if pid := receive(t, l.ready); pid == first {
		t.Fatal("same listener backend after disconnect")
	}
	appendEvent(2)
	if got := receive(t, l.hints); got != sid {
		t.Fatal("lost live notification after reconnect")
	}
	if v, err := sub.Next(ctx); err != nil || v.Len() != 1 || v.Frame(0).Seq != 3 {
		t.Fatal("wrong resume cursor", err)
	}
	l.stop()
	<-l.done
	if _, err := pool.ExecContext(ctx, `SELECT 1`); err != nil {
		t.Fatal("test listener did not release slot")
	}
	var listening bool
	if err := pool.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM pg_listening_channels())`).Scan(&listening); err != nil || listening {
		t.Fatal("subscribed connection recycled", err)
	}
}

func TestPostgresUpgradeReplayFromTwo(t *testing.T) {
	// Reconstruct v2 in a separate schema CREATED by this test. The runtime
	// must refuse it until the operator explicitly runs the pending migrations.
	testPostgresReplayUpgrade(t, 2)
}

func TestPostgresStateUpgradeFromThree(t *testing.T) { testPostgresReplayUpgrade(t, 3) }

func testPostgresReplayUpgrade(t *testing.T, version int) {
	t.Helper()
	d := postgresFixture(t)
	name := strings.Trim(d.schema, `"`) + "_old"
	old, err := New(d.pool, name, d.timeout)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.pool.Exec(`CREATE SCHEMA ` + old.schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := d.pool.Exec(`DROP SCHEMA ` + old.schema + ` CASCADE`); err != nil {
			t.Error(err)
		}
	})
	ddl := migrationOne + "\n" + migrationTwo
	if version == 3 {
		ddl += "\n" + migrationThree
	}
	expand := strings.NewReplacer("{{schema}}", old.schema, "{{replay_channel}}", old.replayChannel())
	if _, err = d.pool.Exec(`CREATE TABLE ` + old.schema + `.web_schema (singleton boolean PRIMARY KEY CHECK(singleton),version integer NOT NULL,checksum text NOT NULL);` + expand.Replace(ddl)); err != nil {
		t.Fatal(err)
	}
	sum, _ := migrationChecksum(version)
	if _, err = d.pool.Exec(`INSERT INTO `+old.schema+`.web_schema VALUES(true,$1,$2)`, version, sum); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if !errors.Is(old.CheckVersion(ctx), ErrMigration) {
		t.Fatal("runtime adopted old schema", version)
	}
	_, ws, _, _ := createPGSession(t, old)
	if err = old.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err = old.CheckVersion(ctx); err != nil {
		t.Fatal(err)
	}
	if err = old.AuthorizeSession(ctx, pgOwner, ws.Journal.ID); err != nil {
		t.Fatal("existing session lost", err)
	}
	for _, name := range []string{"web_runs_live_queue", "web_runs_latest_finished"} {
		var exists bool
		if err := d.pool.QueryRow(`SELECT to_regclass($1) IS NOT NULL`, old.schema+"."+name).Scan(&exists); err != nil || !exists {
			t.Fatal("state index missing after explicit upgrade", name, err)
		}
	}
	if old.replayChannel() == d.replayChannel() {
		t.Fatal("shared cross-schema channel")
	}
	l := observeListener(t, old, nil, nil)
	receive(t, l.ready)
	boundRun(t, old, ws.Journal.ID, "r_upgrade_fixture")
	if got := receive(t, l.hints); got != ws.Journal.ID {
		t.Fatal("upgraded trigger not installed")
	}
}
