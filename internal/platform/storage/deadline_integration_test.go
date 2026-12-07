package storage

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/session"
)

func TestPostgresLockWaitIsBoundedAndDoesNotCommit(t *testing.T) {
	d := postgresFixture(t)
	_, w, _, _ := createPGSession(t, d)
	b := boundRun(t, d, w.Journal.ID, "r_lock_timeout01")
	limited := &DB{pool: d.pool, schema: d.schema, timeout: 100 * time.Millisecond}
	s, err := limited.OpenEventStore(context.Background(), pgOwner, w.Journal.ID, &b)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	lockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	lock, err := d.pool.BeginTx(lockCtx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	if _, err := lock.ExecContext(lockCtx, `SELECT id FROM `+d.schema+`.web_sessions WHERE id=$1 FOR UPDATE`, w.Journal.ID); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if _, err := s.Append(context.Background(), 1, session.TypeUserMessage, session.UserMessage{}); err == nil {
		t.Fatal("lock-blocked append succeeded")
	}
	if time.Since(started) > 2*time.Second {
		t.Fatal("database operation exceeded its bounded deadline")
	}
	if err := lock.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(context.Background(), 1, session.TypeUserMessage, session.UserMessage{}); err == nil {
		t.Fatal("timed-out writer retried")
	}
	if head, err := s.Head(context.Background()); err != nil || head != 1 {
		t.Fatal("timed-out transaction committed", head, err)
	}
}

func TestPostgresReconciliationReadFailureRetainsWorkspace(t *testing.T) {
	d := postgresFixture(t)
	manager, _, _, _ := createPGSession(t, d)
	pending, err := manager.Prepare(context.Background(), pgOwner, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.pool.Close(); err != nil {
		t.Fatal(err)
	}
	if err := manager.Reconcile(context.Background(), d.WorkspaceCommitted); err == nil {
		t.Fatal("database failure became successful absence")
	}
	if _, err := os.Stat(pending.WorkDir); err != nil {
		t.Fatal("database failure deleted an unconfirmed workspace")
	}
	pool, err := OpenPool(context.Background(), os.Getenv("CLAW_POSTGRES_TEST_DSN_FILE"), nil)
	if err != nil {
		t.Fatal("cannot reopen test pool")
	}
	d.pool = pool
}

func TestPostgresRecoveryAndTerminalRunRejectWrites(t *testing.T) {
	for _, state := range []string{"recovery", "terminal"} {
		t.Run(state, func(t *testing.T) {
			d := postgresFixture(t)
			_, w, _, _ := createPGSession(t, d)
			b := boundRun(t, d, w.Journal.ID, "r_blocked_fixture1")
			s, err := d.OpenEventStore(context.Background(), pgOwner, w.Journal.ID, &b)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if state == "recovery" {
				_, err = d.pool.Exec(`UPDATE `+d.schema+`.web_sessions SET recovery_required=true WHERE id=$1`, w.Journal.ID)
			} else {
				_, err = d.pool.Exec(`UPDATE `+d.schema+`.web_runs SET status='interrupted',version=version+1 WHERE id=$1`, b.RunID)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Append(context.Background(), 1, session.TypeUserMessage, session.UserMessage{}); err == nil {
				t.Fatal("blocked run appended")
			}
			if head, err := s.Head(context.Background()); err != nil || head != 1 {
				t.Fatal("rejected append changed prefix", head, err)
			}
		})
	}
}
