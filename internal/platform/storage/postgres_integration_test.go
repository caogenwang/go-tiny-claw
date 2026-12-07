package storage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

var pgOwner = auth.Principal{TenantID: "fixture_tenant", UserID: "fixture_user"}

// No fixture memory DB stands in for PostgreSQL. An unset file is an explicit
// skip; a configured but unreachable/misconfigured database FAILS the test.
func postgresFixture(t *testing.T) *DB {
	t.Helper()
	file := os.Getenv("CLAW_POSTGRES_TEST_DSN_FILE")
	if file == "" {
		t.Skip("PostgreSQL integration not run: CLAW_POSTGRES_TEST_DSN_FILE is unset")
	}
	pool, err := OpenPool(context.Background(), file, nil)
	if err != nil {
		t.Fatal("test PostgreSQL connection unavailable (credentials redacted)")
	}
	var database, user string
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := pool.QueryRowContext(ctx, `SELECT current_database(),current_user`).Scan(&database, &user); err != nil {
		pool.Close()
		t.Fatal("cannot verify test database identity")
	}
	if database != "claw_test" || user != "claw_test_app" {
		pool.Close()
		t.Fatal("refusing database tests outside claw_test / claw_test_app")
	}
	var token [10]byte
	if _, err := rand.Read(token[:]); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	name := "claw_it_" + hex.EncodeToString(token[:])
	d, err := New(pool, name, 5*time.Second)
	if err != nil {
		pool.Close()
		t.Fatal(err)
	}
	// No IF NOT EXISTS: a collision is never adopted or later dropped.
	if _, err := pool.ExecContext(ctx, `CREATE SCHEMA `+d.schema); err != nil {
		pool.Close()
		t.Fatal("cannot create an isolated test schema; test role needs CREATE in claw_test only")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// d.pool may have been reopened by the persistence test. Only the exact
		// schema CREATED ABOVE is removed, never claw or another existing schema.
		if _, err := d.pool.ExecContext(ctx, `DROP SCHEMA `+d.schema+` CASCADE`); err != nil {
			t.Error("could not clean up this test's schema")
		}
		if err := d.pool.Close(); err != nil {
			t.Error("test pool close failed")
		}
	})
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	return d
}

func createPGSession(t *testing.T, d *DB) (*workspace.Manager, *workspace.Workspace, *Creation, []byte) {
	return createPGSessionForOwner(t, d, pgOwner)
}

func createPGSessionForOwner(t *testing.T, d *DB, owner auth.Principal) (*workspace.Manager, *workspace.Workspace, *Creation, []byte) {
	t.Helper()
	base := t.TempDir()
	roots := workspace.Roots{Corpora: filepath.Join(base, "corpora"), Workspaces: filepath.Join(base, "workspaces"), State: filepath.Join(base, "state")}
	for _, name := range []string{roots.Corpora, roots.Workspaces, roots.State} {
		if err := os.Mkdir(name, 0700); err != nil {
			t.Fatal(err)
		}
	}
	catalog, err := workspace.NewCatalog(nil)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := workspace.NewManager(roots, catalog, workspace.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { manager.Close() })
	key, _ := auth.RandomToken()
	c, err := d.BeginCreation(context.Background(), owner, key, CreationFingerprint("", ""))
	if err != nil {
		t.Fatal(err)
	}
	w, err := manager.Prepare(context.Background(), owner, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.BindCreation(context.Background(), c, w.Journal); err != nil {
		t.Fatal(err)
	}
	raw, err := d.CompleteCreation(context.Background(), c, w, "fixture-model", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Confirm(w.Journal.ID); err != nil {
		t.Fatal(err)
	}
	return manager, w, c, raw
}

// These are DB row fixtures, NOT production queue/claim/finalization methods.
// The actual scheduler and execution-resource close evidence arrive in step 5.
func boundRun(t *testing.T, d *DB, sid, rid string) RunBinding {
	t.Helper()
	b := RunBinding{RunID: rid, DeploymentID: "fixture-deploy", InstanceID: "fixture-instance", Generation: "fixture-generation"}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := d.pool.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_runs(id,session_id,created_at,status,version,deployment_id,instance_id,generation,before_seq) SELECT $1,id,clock_timestamp(),'running',1,$3,$4,$5,head_seq FROM `+d.schema+`.web_sessions WHERE id=$2`, rid, sid, b.DeploymentID, b.InstanceID, b.Generation)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestPostgresCreationOwnershipReplayAndRecovery(t *testing.T) {
	d := postgresFixture(t)
	m, w, c, first := createPGSession(t, d)
	ctx := context.Background()
	if err := d.Migrate(ctx); err != nil {
		t.Fatal("idempotent migration", err)
	}
	if err := d.CheckVersion(ctx); err != nil {
		t.Fatal(err)
	}
	replay, err := d.BeginCreation(ctx, pgOwner, c.Key, c.Fingerprint)
	if err != nil || string(replay.Response) != string(first) || replay.SessionID != w.Journal.ID {
		t.Fatal("replayed different resource/response", err)
	}
	if _, err := d.BeginCreation(ctx, pgOwner, c.Key, CreationFingerprint("c_fixture001", "")); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatal(err)
	}
	for _, p := range []auth.Principal{{TenantID: pgOwner.TenantID, UserID: "other"}, {TenantID: "other", UserID: pgOwner.UserID}} {
		if err := d.AuthorizeSession(ctx, p, w.Journal.ID); !errors.Is(err, workspace.ErrNotFound) {
			t.Fatal("ownership bypass", err)
		}
	}
	if err := m.Reconcile(ctx, d.WorkspaceCommitted); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(w.WorkDir); err != nil {
		t.Fatal("committed workspace deleted")
	}
	wrong := w.Journal
	wrong.Token = "wrong"
	if _, err := d.WorkspaceCommitted(ctx, wrong); !errors.Is(err, workspace.ErrReconcile) {
		t.Fatal("journal mismatch became absence", err)
	}
	pending, err := m.Prepare(ctx, pgOwner, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Reconcile(ctx, d.WorkspaceCommitted); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(pending.WorkDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("owned uncommitted workspace not compensated")
	}
}

func TestPostgresConcurrentExpectedSequence(t *testing.T) {
	d := postgresFixture(t)
	_, w, _, _ := createPGSession(t, d)
	b := boundRun(t, d, w.Journal.ID, "r_concurrent001")
	const writers = 24
	stores := make([]*EventStore, writers)
	for i := range stores {
		var err error
		stores[i], err = d.OpenEventStore(context.Background(), pgOwner, w.Journal.ID, &b)
		if err != nil {
			t.Fatal(err)
		}
	}
	var successes atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, s := range stores {
		wg.Add(1)
		go func(s *EventStore) {
			defer wg.Done()
			defer s.Close()
			<-start
			seq, err := s.Append(context.Background(), 1, session.TypeUserMessage, session.UserMessage{Content: "committed once"})
			if err == nil {
				if seq != 2 {
					t.Error("wrong acknowledgment")
				}
				successes.Add(1)
			} else if !errors.Is(err, session.ErrConflict) {
				t.Error(err)
			}
		}(s)
	}
	close(start)
	wg.Wait()
	if successes.Load() != 1 {
		t.Fatal("expected exactly one committed append", successes.Load())
	}
	var head, count, before, first, last, version int64
	err := d.pool.QueryRow(`SELECT s.head_seq,(SELECT count(*) FROM `+d.schema+`.web_events e WHERE e.session_id=s.id),r.before_seq,r.start_seq,r.end_seq,r.version FROM `+d.schema+`.web_sessions s JOIN `+d.schema+`.web_runs r ON r.session_id=s.id WHERE s.id=$1`, w.Journal.ID).Scan(&head, &count, &before, &first, &last, &version)
	if err != nil || head != 2 || count != 2 || before != 1 || first != 2 || last != 2 || version != 2 {
		t.Fatal("event/run atomicity", err, head, count, before, first, last, version)
	}
}

func TestPostgresRollbackDoesNotSkipSequenceOrUpdateRun(t *testing.T) {
	d := postgresFixture(t)
	_, w, _, _ := createPGSession(t, d)
	b := boundRun(t, d, w.Journal.ID, "r_rollback001")
	ctx := context.Background()
	// A real server-side exception AFTER the event/head updates have occurred.
	_, err := d.pool.Exec(`CREATE FUNCTION ` + d.schema + `.reject_run_update() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'fixture transaction failure'; END $$; CREATE TRIGGER reject_run_update BEFORE UPDATE ON ` + d.schema + `.web_runs FOR EACH ROW EXECUTE FUNCTION ` + d.schema + `.reject_run_update()`)
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.OpenEventStore(ctx, pgOwner, w.Journal.ID, &b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(ctx, 1, session.TypeUserMessage, session.UserMessage{Content: "rolled back"}); err == nil {
		t.Fatal("transaction unexpectedly succeeded")
	}
	if _, err := d.pool.Exec(`DROP TRIGGER reject_run_update ON ` + d.schema + `.web_runs`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(ctx, 1, session.TypeUserMessage, session.UserMessage{}); err == nil {
		t.Fatal("failed writer retried")
	}
	s.Close()
	fresh, err := d.OpenEventStore(ctx, pgOwner, w.Journal.ID, &b)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if head, err := fresh.Head(ctx); err != nil || head != 1 {
		t.Fatal("rollback advanced head", head, err)
	}
	var version int64
	if err := d.pool.QueryRow(`SELECT version FROM `+d.schema+`.web_runs WHERE id=$1`, b.RunID).Scan(&version); err != nil || version != 1 {
		t.Fatal("rollback changed run version", err, version)
	}
	if seq, err := fresh.Append(ctx, 1, session.TypeUserMessage, session.UserMessage{Content: "after rollback"}); err != nil || seq != 2 {
		t.Fatal("rollback skipped sequence", seq, err)
	}
}

func TestPostgresTwoRunsDerivationAndConnectionReopen(t *testing.T) {
	d := postgresFixture(t)
	_, w, _, _ := createPGSession(t, d)
	ctx := context.Background()
	file, err := session.Start(filepath.Join(t.TempDir(), "reference.jsonl"), w.Journal.ID, w.WorkDir, "fixture-model")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for i, u := range []session.Usage{{PromptTokens: 10, CompletionTokens: 3}, {PromptTokens: 7, CompletionTokens: 2}} {
		rid := []string{"r_usage_first01", "r_usage_second1"}[i]
		b := boundRun(t, d, w.Journal.ID, rid)
		store, err := d.OpenEventStore(ctx, pgOwner, w.Journal.ID, &b)
		if err != nil {
			t.Fatal(err)
		}
		sess, err := session.OpenWithStore(ctx, store)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []*session.Session{sess, file} {
			if err := s.AppendTurnStart(i + 1); err != nil {
				t.Fatal(err)
			}
			if err := s.AppendUserMessage("run input"); err != nil {
				t.Fatal(err)
			}
			if err := s.AppendAssistantMessage(schema.Message{Role: schema.RoleAssistant, Content: "reply", Usage: &schema.Usage{PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens}}, session.PhaseAction); err != nil {
				t.Fatal(err)
			}
			if err := s.AppendTurnEnd(i+1, session.ReasonModelStopped); err != nil {
				t.Fatal(err)
			}
			if _, err := s.AppendSessionEnd(session.ReasonModelStopped); err != nil {
				t.Fatal(err)
			}
		}
		if err := sess.Close(); err != nil {
			t.Fatal(err)
		}
		// Fixture transition, not a claim that production success/close was proved.
		if _, err := d.pool.Exec(`UPDATE `+d.schema+`.web_runs SET status='succeeded',version=version+1 WHERE id=$1`, rid); err != nil {
			t.Fatal(err)
		}
		got, err := d.RunUsage(ctx, pgOwner, rid)
		if err != nil || got.Completeness != "partial" || *got.PromptTokens != int64(u.PromptTokens) || *got.CompletionTokens != int64(u.CompletionTokens) {
			t.Fatal("run usage became cumulative", got, err)
		}
	}
	if err := d.pool.Close(); err != nil {
		t.Fatal(err)
	}
	// Actually reopen the SQL pool/connections, not just the logical Store handle.
	pool, err := OpenPool(ctx, os.Getenv("CLAW_POSTGRES_TEST_DSN_FILE"), nil)
	if err != nil {
		t.Fatal("reopen PostgreSQL connection failed")
	}
	d.pool = pool
	read, err := d.OpenEventStore(ctx, pgOwner, w.Journal.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := session.OpenWithStore(ctx, read)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	if resumed.Path() != "" {
		t.Fatal("PostgreSQL session depended on a path")
	}
	dbEvents, err := resumed.Events(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fileEvents, err := file.Events(ctx)
	if err != nil {
		t.Fatal(err)
	}
	dbMessages, err := session.DeriveMessages(dbEvents, session.DeriveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	fileMessages, err := session.DeriveMessages(fileEvents, session.DeriveOptions{})
	if err != nil || !reflect.DeepEqual(dbMessages, fileMessages) {
		t.Fatal("database/file derivation differs", err)
	}
}

func TestPostgresRejectsOldExecutorAndBrokenCommittedPrefix(t *testing.T) {
	d := postgresFixture(t)
	_, w, _, _ := createPGSession(t, d)
	b := boundRun(t, d, w.Journal.ID, "r_fenced_fixture1")
	ctx := context.Background()
	s, err := d.OpenEventStore(ctx, pgOwner, w.Journal.ID, &b)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := d.pool.Exec(`UPDATE `+d.schema+`.web_runs SET generation='changed' WHERE id=$1`, b.RunID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(ctx, 1, session.TypeUserMessage, session.UserMessage{}); !errors.Is(err, ErrExecution) {
		t.Fatal("stale executor appended", err)
	}
	read, err := d.OpenEventStore(ctx, pgOwner, w.Journal.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	if _, err := read.Append(ctx, 1, session.TypeUserMessage, session.UserMessage{}); !errors.Is(err, ErrReadOnly) {
		t.Fatal(err)
	}
	if _, err := read.ReadAfter(ctx, 2, 10); !errors.Is(err, session.ErrInvalidRange) {
		t.Fatal(err)
	}
	if _, err := d.pool.Exec(`DELETE FROM `+d.schema+`.web_events WHERE session_id=$1 AND seq=1`, w.Journal.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := read.ReadAfter(ctx, 0, 10); !errors.Is(err, session.ErrCorrupt) {
		t.Fatal("missing committed event became empty history", err)
	}
}

func TestPostgresIdempotencyReservationHasOneCreator(t *testing.T) {
	d := postgresFixture(t)
	var wg sync.WaitGroup
	var creators atomic.Int32
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := d.BeginCreation(context.Background(), pgOwner, "same_create_key_12345", CreationFingerprint("", ""))
			if err == nil {
				creators.Add(1)
			} else if !errors.Is(err, ErrInProgress) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if creators.Load() != 1 {
		t.Fatal("multiple workspace creators", creators.Load())
	}
}
