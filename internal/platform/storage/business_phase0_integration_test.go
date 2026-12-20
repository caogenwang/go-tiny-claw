package storage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	phase0DSNFile = "CLAW_BUSINESS_PHASE0_TEST_DSN_FILE"
	phase0DB      = "claw_business_phase0"
)

// Opt in with a private DSN file for a disposable PG17 instance: a PostgreSQL
// URL with an explicit password, loopback IP, port, and ?sslmode=disable. Both
// the database and login role must be claw_business_phase0. Never fall back to
// a repository DSN, a service file, .pgpass, a socket, or another host.
func phase0Config(t *testing.T) *pgx.ConnConfig {
	t.Helper()
	path := os.Getenv(phase0DSNFile)
	if path == "" {
		t.Skip(phase0DSNFile + " is unset; no PostgreSQL connection attempted")
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		t.Fatal("phase 0 DSN must be a private regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal("cannot open phase 0 DSN file")
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) || opened.Mode().Perm()&0077 != 0 {
		t.Fatal("phase 0 DSN file changed while opening")
	}
	const maxDSNSize = 4096
	raw, err := io.ReadAll(io.LimitReader(f, maxDSNSize+1))
	if err != nil || len(raw) > maxDSNSize {
		t.Fatal("cannot read phase 0 DSN file")
	}
	u, err := url.Parse(strings.TrimSpace(string(raw)))
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") ||
		u.User.Username() != phase0DB || u.Path != "/"+phase0DB ||
		(u.Hostname() != "127.0.0.1" && u.Hostname() != "::1") ||
		u.RawQuery != "sslmode=disable" || u.Fragment != "" {
		t.Fatal("phase 0 requires a dedicated loopback PostgreSQL URL with sslmode=disable")
	}
	password, _ := u.User.Password()
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	if password == "" || err != nil || port == 0 || os.Getenv("PGSERVICE") != "" {
		t.Fatal("phase 0 requires an explicit port and password and no PGSERVICE")
	}
	// pgx reads the configured passfile even with an explicit password.
	u.RawQuery += "&passfile=/dev/null&connect_timeout=5&target_session_attrs=any"
	cfg, err := pgx.ParseConfig(u.String())
	if err != nil || cfg.Host != u.Hostname() || uint64(cfg.Port) != port || cfg.Database != phase0DB ||
		cfg.User != phase0DB || cfg.TLSConfig != nil || len(cfg.Fallbacks) != 0 {
		t.Fatal("invalid phase 0 PostgreSQL connection configuration")
	}
	// Replace ambient runtime options (such as PGOPTIONS and PGAPPNAME).
	cfg.RuntimeParams = map[string]string{
		"application_name":                    "claw_business_phase0",
		"search_path":                         "pg_catalog",
		"statement_timeout":                   "10000",
		"lock_timeout":                        "7000",
		"idle_in_transaction_session_timeout": "15000",
	}
	return cfg
}

func phase0Context(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func phase0Connect(t *testing.T, ctx context.Context, cfg *pgx.ConnConfig) *pgx.Conn {
	t.Helper()
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal("cannot connect to phase 0 PostgreSQL (DSN redacted)")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		phase0Must(t, "close phase 0 connection", conn.Close(ctx))
	})
	var dedicated bool
	phase0Must(t, "verify server identity", conn.QueryRow(ctx, `SELECT
		current_database() = $1 AND current_user = $1 AND session_user = $1
		AND current_setting('server_version_num')::integer BETWEEN 170000 AND 179999
		AND version() LIKE 'PostgreSQL 17.%'`, phase0DB).Scan(&dedicated))
	if !dedicated {
		t.Fatal("refusing SQL fixtures outside the dedicated PostgreSQL 17 database and login role")
	}
	return conn
}

func phase0Must(t *testing.T, operation string, err error) {
	t.Helper()
	if err == nil {
		return
	}
	// Driver errors may contain connection parameters. Only report a SQLSTATE
	// and the test's fixed operation label, not errors or server message text.
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		t.Fatalf("%s: SQLSTATE %.5s", operation, pgErr.Code)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		t.Fatalf("%s: context ended", operation)
	}
	t.Fatalf("%s: PostgreSQL operation failed (details redacted)", operation)
}

func phase0Exec(t *testing.T, ctx context.Context, conn *pgx.Conn, query string, args ...any) {
	t.Helper()
	_, err := conn.Exec(ctx, query, args...)
	phase0Must(t, "execute fixture SQL", err)
}

// These are SQL feasibility probes, not production storage methods or a migration.
// Partial indexes keep the candidate sets separate from the retained history; the
// test verifies query membership and the limit+1 boundary, not a planner choice.
func phase0InventoryTables(t *testing.T, ctx context.Context, conn *pgx.Conn) {
	t.Helper()
	phase0Exec(t, ctx, conn, `CREATE TEMP TABLE phase0_sessions (
		id integer PRIMARY KEY, tenant_id text NOT NULL, owner_id text NOT NULL,
		kind text NOT NULL CHECK (kind IN ('ordinary','business')), UNIQUE (id, kind)
	)`)
	phase0Exec(t, ctx, conn, `CREATE TEMP TABLE phase0_runs (
		id integer PRIMARY KEY, session_id integer NOT NULL, kind text NOT NULL,
		status text NOT NULL CHECK (status IN ('queued','running','cancel_requested','succeeded','failed','interrupted','canceled')),
		FOREIGN KEY (session_id, kind) REFERENCES pg_temp.phase0_sessions (id, kind)
	)`)
	phase0Exec(t, ctx, conn, `CREATE TEMP TABLE phase0_allocations (
		id integer PRIMARY KEY, run_id integer NOT NULL REFERENCES pg_temp.phase0_runs (id),
		kind text NOT NULL CHECK (kind IN ('work','trace')), reclaimed boolean NOT NULL DEFAULT false
	)`)
	phase0Exec(t, ctx, conn, `CREATE INDEX ON pg_temp.phase0_sessions (id) WHERE kind='ordinary'`)
	phase0Exec(t, ctx, conn, `CREATE INDEX ON pg_temp.phase0_runs (id) WHERE kind='business' AND status IN ('queued','running','cancel_requested')`)
	phase0Exec(t, ctx, conn, `CREATE INDEX ON pg_temp.phase0_allocations (id) WHERE NOT reclaimed`)
}

func phase0Admit(t *testing.T, ctx context.Context, conn *pgx.Conn, id int32, kind string, limit int, want bool) {
	t.Helper()
	// Deliberately single-connection: count-based admission here is not a
	// concurrent reservation algorithm or a proposal for production limits.
	var inserted int32
	err := conn.QueryRow(ctx, `INSERT INTO pg_temp.phase0_sessions (id,tenant_id,owner_id,kind)
		SELECT $1::integer,'tenant','alice',$2::text WHERE
		(SELECT count(*) FROM pg_temp.phase0_sessions WHERE kind=$2) < $3::bigint
		RETURNING id`, id, kind, limit).Scan(&inserted)
	if !want && errors.Is(err, pgx.ErrNoRows) {
		return
	}
	phase0Must(t, "admit fixture session", err)
	if !want || inserted != id {
		t.Fatalf("admission for %s session %d: got %d, want admitted=%t", kind, id, inserted, want)
	}
}

func phase0AssertInventory(t *testing.T, ctx context.Context, conn *pgx.Conn, ordinary []int32, allocations []int32) {
	t.Helper()
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly, IsoLevel: pgx.RepeatableRead})
	phase0Must(t, "begin simulated startup inventory", err)
	defer tx.Rollback(ctx)
	var gotOrdinary, gotRuns, gotAllocations []int32
	phase0Must(t, "inventory bounded candidate sets", tx.QueryRow(ctx, `SELECT
		ARRAY(SELECT id FROM pg_temp.phase0_sessions WHERE kind='ordinary' ORDER BY id LIMIT 33),
		ARRAY(SELECT id FROM pg_temp.phase0_runs WHERE kind='business' AND status IN ('queued','running','cancel_requested') ORDER BY id LIMIT 4),
		ARRAY(SELECT id FROM pg_temp.phase0_allocations WHERE NOT reclaimed ORDER BY id LIMIT 4)`).Scan(&gotOrdinary, &gotRuns, &gotAllocations))
	phase0Must(t, "commit simulated startup inventory", tx.Commit(ctx))
	if !slices.Equal(gotOrdinary, ordinary) || !slices.Equal(gotRuns, []int32{1, 2, 3}) || !slices.Equal(gotAllocations, allocations) {
		t.Fatalf("inventory: ordinary=%v runs=%v allocations=%v; want ordinary=%v runs=[1 2 3] allocations=%v",
			gotOrdinary, gotRuns, gotAllocations, ordinary, allocations)
	}
}

// Re-run the startup-shaped queries in a new read-only transaction on the
// same fixture connection. This simulates an inventory decision at startup;
// temp rows cannot survive a real reconnect or demonstrate a Web restart.
func TestBusinessPhase0CapacityAndSimulatedStartupInventory(t *testing.T) {
	cfg := phase0Config(t)
	ctx := phase0Context(t)
	conn := phase0Connect(t, ctx, cfg)
	phase0InventoryTables(t, ctx, conn)

	const ordinaryLimit, businessLimit, initialBusiness = 32, 40, 37
	var ordinary []int32
	for id := int32(-ordinaryLimit + 1); id < 0; id++ {
		phase0Admit(t, ctx, conn, id, "ordinary", ordinaryLimit, true)
		ordinary = append(ordinary, id)
	}
	for id := int32(1); id <= initialBusiness; id++ {
		phase0Admit(t, ctx, conn, id, "business", businessLimit, true)
	}
	phase0Exec(t, ctx, conn, `INSERT INTO pg_temp.phase0_runs (id,session_id,kind,status)
		SELECT id,id,kind,CASE id WHEN -1 THEN 'running' WHEN 1 THEN 'queued' WHEN 2 THEN 'running'
		WHEN 3 THEN 'cancel_requested' ELSE (ARRAY['succeeded','failed','interrupted','canceled'])[id % 4 + 1] END
		FROM pg_temp.phase0_sessions WHERE kind='business' OR id=-1`)
	phase0Exec(t, ctx, conn, `INSERT INTO pg_temp.phase0_allocations (id,run_id,kind,reclaimed) VALUES
		(20,2,'work',false),(21,2,'trace',false),(40,4,'work',false),(41,4,'trace',true),(50,5,'work',true)`)
	phase0AssertInventory(t, ctx, conn, ordinary, []int32{20, 21, 40})

	for id := int32(initialBusiness + 1); id <= businessLimit; id++ {
		phase0Admit(t, ctx, conn, id, "business", businessLimit, true)
	}
	phase0AssertInventory(t, ctx, conn, ordinary, []int32{20, 21, 40})
	phase0Admit(t, ctx, conn, businessLimit+1, "business", businessLimit, false)

	// Same fixture tenant and owner can fill the last ordinary slot even when
	// business creation is denied. Ordinary overflow is still denied as before.
	phase0Admit(t, ctx, conn, -ordinaryLimit, "ordinary", ordinaryLimit, true)
	phase0Admit(t, ctx, conn, -ordinaryLimit-1, "ordinary", ordinaryLimit, false)
	ordinary = append([]int32{-ordinaryLimit}, ordinary...)
	var business, historical int
	phase0Must(t, "read retained fixture rows at the hard ceiling", conn.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM pg_temp.phase0_sessions WHERE kind='business'),
		(SELECT count(*) FROM pg_temp.phase0_runs r JOIN pg_temp.phase0_sessions s ON r.session_id=s.id
		 WHERE s.tenant_id='tenant' AND s.owner_id='alice' AND r.kind='business'
		 AND r.status IN ('succeeded','failed','interrupted','canceled'))`).Scan(&business, &historical))
	if business != businessLimit || historical != initialBusiness-3 {
		t.Fatalf("expected %d business sessions and %d terminal runs; got %d and %d", businessLimit, initialBusiness-3, business, historical)
	}
	// A terminal run's unreclaimed allocation remains in the inventory. An
	// explicit simulated reclaim removes only that allocation from the candidates.
	phase0Exec(t, ctx, conn, `UPDATE pg_temp.phase0_allocations SET reclaimed=true WHERE id=40`)
	phase0AssertInventory(t, ctx, conn, ordinary, []int32{20, 21})
}

func TestBusinessPhase0ClaimedBeforeSeqAndParentChildIntervals(t *testing.T) {
	cfg := phase0Config(t)
	ctx := phase0Context(t)
	conn := phase0Connect(t, ctx, cfg)
	phase0Exec(t, ctx, conn, `CREATE TEMP TABLE phase0_heads (id integer PRIMARY KEY, head_seq bigint NOT NULL)`)
	phase0Exec(t, ctx, conn, `CREATE TEMP TABLE phase0_claims (
		id text PRIMARY KEY, parent_run_id text REFERENCES pg_temp.phase0_claims (id),
		status text NOT NULL, before_seq bigint, end_seq bigint
	)`)
	phase0Exec(t, ctx, conn, `CREATE TEMP TABLE phase0_events (seq bigint PRIMARY KEY, run_id text REFERENCES pg_temp.phase0_claims (id))`)
	phase0Exec(t, ctx, conn, `INSERT INTO pg_temp.phase0_heads VALUES (1,1)`)
	phase0Exec(t, ctx, conn, `INSERT INTO pg_temp.phase0_claims (id,status) VALUES ('route','queued')`)
	phase0Exec(t, ctx, conn, `INSERT INTO pg_temp.phase0_events VALUES (1,NULL)`)

	claim := func(runID string, want int64) int64 {
		t.Helper()
		tx, err := conn.Begin(ctx)
		phase0Must(t, "begin claim fixture", err)
		defer tx.Rollback(ctx)
		var lockedHead, claimedBefore, persistedBefore int64
		phase0Must(t, "lock session head", tx.QueryRow(ctx, `SELECT head_seq FROM pg_temp.phase0_heads WHERE id=1 FOR UPDATE`).Scan(&lockedHead))
		phase0Must(t, "capture claim value", tx.QueryRow(ctx, `UPDATE pg_temp.phase0_claims SET status='running',before_seq=$2
			WHERE id=$1 AND status='queued' RETURNING before_seq`, runID, lockedHead).Scan(&claimedBefore))
		phase0Must(t, "commit phase 0 claim", tx.Commit(ctx))
		phase0Must(t, "read committed claim value", conn.QueryRow(ctx, `SELECT before_seq FROM pg_temp.phase0_claims WHERE id=$1`, runID).Scan(&persistedBefore))
		if claimedBefore != want || claimedBefore != persistedBefore || claimedBefore != lockedHead {
			t.Fatalf("%s claim: captured=%d persisted=%d head=%d want=%d", runID, claimedBefore, persistedBefore, lockedHead, want)
		}
		return claimedBefore
	}

	parentBefore := claim("route", 1)
	phase0Exec(t, ctx, conn, `INSERT INTO pg_temp.phase0_events VALUES (2,'route'),(3,'route')`)
	phase0Exec(t, ctx, conn, `UPDATE pg_temp.phase0_heads SET head_seq=3 WHERE id=1`)
	phase0Exec(t, ctx, conn, `WITH parent AS (
		UPDATE pg_temp.phase0_claims SET status='succeeded',end_seq=3 WHERE id='route' AND before_seq=$1 RETURNING id
	) INSERT INTO pg_temp.phase0_claims (id,parent_run_id,status) SELECT 'child',id,'queued' FROM parent`, parentBefore)
	childBefore := claim("child", 3)
	phase0Exec(t, ctx, conn, `INSERT INTO pg_temp.phase0_events VALUES (4,'child'),(5,'child'),(6,NULL)`)
	phase0Exec(t, ctx, conn, `UPDATE pg_temp.phase0_claims SET status='succeeded',end_seq=5 WHERE id='child' AND before_seq=$1`, childBefore)
	phase0Exec(t, ctx, conn, `UPDATE pg_temp.phase0_heads SET head_seq=6 WHERE id=1`)

	for _, want := range []struct {
		id     string
		before int64
		seqs   []int64
	}{{"route", parentBefore, []int64{2, 3}}, {"child", childBefore, []int64{4, 5}}} {
		var seqs []int64
		var owners []string
		phase0Must(t, "read the original bounded event interval", conn.QueryRow(ctx, `SELECT
			array_agg(e.seq ORDER BY e.seq),array_agg(COALESCE(e.run_id,'') ORDER BY e.seq)
			FROM pg_temp.phase0_events e JOIN pg_temp.phase0_claims r ON r.id=$1
			WHERE e.seq > $2 AND e.seq <= r.end_seq`, want.id, want.before).Scan(&seqs, &owners))
		if !slices.Equal(seqs, want.seqs) || !slices.Equal(owners, []string{want.id, want.id}) {
			t.Fatalf("%s interval: got sequences %v and run IDs %v; want sequences %v owned by %s", want.id, seqs, owners, want.seqs, want.id)
		}
	}
}

// Optional cross-connection fixture, provisioned separately ONLY in the
// disposable test database. Temp tables cannot share row locks across sessions.
// CREATE SCHEMA phase0_lock_fixture;
// CREATE UNLOGGED TABLE phase0_lock_fixture.lock_rows (
//
//	fixture text NOT NULL, lock_key text NOT NULL, version integer NOT NULL DEFAULT 1,
//	allowed boolean NOT NULL DEFAULT true, published boolean, PRIMARY KEY (fixture, lock_key));
func TestBusinessPhase0AuthorizationRowLock(t *testing.T) {
	cfg := phase0Config(t)
	ctx := phase0Context(t)
	mutator := phase0Connect(t, ctx, cfg)
	var guarded bool
	err := mutator.QueryRow(ctx, `SELECT c.relkind='r' AND c.relpersistence='u'
		AND c.relowner=(SELECT oid FROM pg_roles WHERE rolname=current_user)
		AND n.nspowner=c.relowner AND NOT c.relhastriggers AND NOT c.relhasrules AND NOT c.relrowsecurity
		AND NOT EXISTS (SELECT 1 FROM pg_inherits WHERE inhrelid=c.oid OR inhparent=c.oid)
		FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
		WHERE n.nspname='phase0_lock_fixture' AND c.relname='lock_rows'`).Scan(&guarded)
	if errors.Is(err, pgx.ErrNoRows) {
		t.Skip("optional phase0_lock_fixture.lock_rows not provisioned; row-lock concurrency not verified")
	}
	phase0Must(t, "verify optional lock fixture", err)
	if !guarded {
		t.Fatal("refusing unsafe phase 0 lock fixture")
	}

	for _, tc := range []struct {
		name    string
		allowed bool
	}{{"revocation", false}, {"version_change", true}} {
		t.Run(tc.name, func(t *testing.T) {
			finalizer := phase0Connect(t, ctx, cfg)
			var nonce [16]byte
			if _, err := rand.Read(nonce[:]); err != nil {
				t.Fatal("cannot generate a private lock fixture key")
			}
			fixture := hex.EncodeToString(nonce[:])
			phase0Exec(t, ctx, mutator, `INSERT INTO phase0_lock_fixture.lock_rows (fixture,lock_key)
				VALUES ($1,'queue_guard'),($1,'session'),($1,'run'),($1,'authorization')`, fixture)
			t.Cleanup(func() {
				cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				phase0Exec(t, cleanup, mutator, `DELETE FROM phase0_lock_fixture.lock_rows WHERE fixture=$1`, fixture)
			})

			// The mutator locks only authorization, never queue/session/run.
			tx, err := mutator.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
			phase0Must(t, "begin authorization mutation", err)
			defer tx.Rollback(ctx)
			var nextVersion int
			phase0Must(t, "lock and update authorization", tx.QueryRow(ctx, `UPDATE phase0_lock_fixture.lock_rows
				SET allowed=$2,version=version+1 WHERE fixture=$1 AND lock_key='authorization' AND version=1
				RETURNING version`, fixture, tc.allowed).Scan(&nextVersion))
			if nextVersion != 2 {
				t.Fatalf("authorization version = %d, want 2", nextVersion)
			}

			pid := int32(finalizer.PgConn().PID())
			finishCtx, cancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				done <- phase0FinalizeLockFixture(finishCtx, finalizer, fixture, 1)
			}()
			defer func() { cancel(); <-stopped }()

			// Confirm actual server-side blocking instead of sleeping and assuming
			// the goroutine reached the authorization row before mutation commits.
			wait, stopWaiting := context.WithTimeout(ctx, 4*time.Second)
			defer stopWaiting()
			tick := time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
			for {
				var blocked bool
				phase0Must(t, "observe row-lock blocking", tx.QueryRow(wait, `SELECT pg_backend_pid()=ANY(pg_blocking_pids($1))`, pid).Scan(&blocked))
				if blocked {
					break
				}
				select {
				case err := <-done:
					phase0Must(t, "finalize probe returned early", err)
					t.Fatal("finalize probe did not wait on authorization")
				case <-wait.Done():
					t.Fatal("finalize probe did not reach the locked authorization row")
				case <-tick.C:
				}
			}
			phase0Must(t, "commit authorization mutation", tx.Commit(ctx))
			select {
			case err := <-done:
				phase0Must(t, "finish serialized finalization", err)
			case <-ctx.Done():
				t.Fatal("finalize probe did not finish after authorization mutation")
			}
			var published, allowed bool
			var version int
			phase0Must(t, "read both committed outcomes", mutator.QueryRow(ctx, `SELECT r.published,a.version,a.allowed
				FROM phase0_lock_fixture.lock_rows r JOIN phase0_lock_fixture.lock_rows a USING (fixture)
				WHERE r.fixture=$1 AND r.lock_key='run' AND a.lock_key='authorization'`, fixture).Scan(&published, &version, &allowed))
			if published || version != nextVersion || allowed != tc.allowed {
				t.Fatalf("finalized with published=%t authorization version=%d allowed=%t, want false/%d/%t", published, version, allowed, nextVersion, tc.allowed)
			}
		})
	}
}

func phase0FinalizeLockFixture(ctx context.Context, conn *pgx.Conn, fixture string, boundVersion int) error {
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	for _, key := range []string{"queue_guard", "session", "run"} {
		var found string
		if err := tx.QueryRow(ctx, `SELECT lock_key FROM phase0_lock_fixture.lock_rows WHERE fixture=$1 AND lock_key=$2 FOR UPDATE`, fixture, key).Scan(&found); err != nil {
			return err
		}
	}
	var version int
	var allowed bool
	if err := tx.QueryRow(ctx, `SELECT version,allowed FROM phase0_lock_fixture.lock_rows
		WHERE fixture=$1 AND lock_key='authorization' FOR UPDATE`, fixture).Scan(&version, &allowed); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE phase0_lock_fixture.lock_rows SET published=$2 WHERE fixture=$1 AND lock_key='run'`, fixture, allowed && version == boundVersion); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
