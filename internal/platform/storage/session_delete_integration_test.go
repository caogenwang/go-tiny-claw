package storage

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
)

func TestPostgresSessionDeletionSerializesDuplicateRequests(t *testing.T) {
	d := postgresFixture(t)
	_, w, _, _ := createPGSession(t, d)
	ctx := context.Background()

	first, err := d.PrepareSessionDeletion(ctx, pgOwner, w.Journal.ID)
	if err != nil {
		t.Fatal(err)
	}
	if first != w.Journal {
		t.Fatal("deletion intent changed the original journal")
	}
	if _, err := d.PrepareSessionDeletion(ctx, pgOwner, w.Journal.ID); !errors.Is(err, ErrDeletionInProgress) {
		t.Fatalf("duplicate deletion returned %v, want ErrDeletionInProgress", err)
	}

	var count int
	if err := d.pool.QueryRowContext(ctx, `SELECT count(*) FROM `+d.schema+`.web_session_deletions WHERE session_id=$1`, w.Journal.ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("got %d deletion intents, want one", count)
	}
}

func TestPostgresSessionDeletionAndAcceptRunAreSerialized(t *testing.T) {
	d := postgresFixture(t)
	permit, _ := startedFixture(t, d)
	_, w, _, _ := createPGSession(t, d)
	ctx := context.Background()

	if _, err := d.AcceptRun(ctx, permit, pgOwner, w.Journal.ID, strings.Repeat("a", 16), "task", fixtureQueueLimits); err != nil {
		t.Fatal(err)
	}
	if _, err := d.PrepareSessionDeletion(ctx, pgOwner, w.Journal.ID); !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("deletion returned %v with an active run, want ErrSessionBusy", err)
	}

	var deletionCount int
	if err := d.pool.QueryRowContext(ctx, `SELECT count(*) FROM `+d.schema+`.web_session_deletions WHERE session_id=$1`, w.Journal.ID).Scan(&deletionCount); err != nil {
		t.Fatal(err)
	}
	if deletionCount != 0 {
		t.Fatal("active run left a deletion intent")
	}

	if _, err := d.pool.ExecContext(ctx, `UPDATE `+d.schema+`.web_runs SET status='succeeded',version=version+1 WHERE session_id=$1`, w.Journal.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.PrepareSessionDeletion(ctx, pgOwner, w.Journal.ID); !errors.Is(err, ErrSessionNotEmpty) {
		t.Fatalf("terminal run returned %v, want ErrSessionNotEmpty", err)
	}
}

func TestPostgresSessionDeletionBlocksAcceptRunAndRecoversWithEvidence(t *testing.T) {
	d := postgresFixture(t)
	permit, _ := startedFixture(t, d)
	_, w, _, _ := createPGSession(t, d)
	ctx := context.Background()

	journal, err := d.PrepareSessionDeletion(ctx, pgOwner, w.Journal.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.AcceptRun(ctx, permit, pgOwner, w.Journal.ID, strings.Repeat("b", 16), "task", fixtureQueueLimits); !errors.Is(err, ErrDeletionInProgress) {
		t.Fatalf("accept after deletion returned %v, want ErrDeletionInProgress", err)
	}
	pending, err := d.PendingSessionDeletions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0] != journal {
		t.Fatalf("pending deletion evidence mismatch: %#v", pending)
	}

	if err := d.FinalizeSessionDeletion(ctx, pgOwner, w.Journal.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.PrepareSessionDeletion(ctx, pgOwner, w.Journal.ID); !errors.Is(err, workspace.ErrNotFound) {
		t.Fatalf("deleted session returned %v", err)
	}
}

func TestPostgresSessionDeletionIsolatesOwners(t *testing.T) {
	d := postgresFixture(t)
	_, w, _, _ := createPGSession(t, d)
	other := auth.Principal{TenantID: pgOwner.TenantID, UserID: "fixture_other"}
	ctx := context.Background()

	if _, err := d.PrepareSessionDeletion(ctx, other, w.Journal.ID); !errors.Is(err, workspace.ErrNotFound) {
		t.Fatalf("other owner deletion returned %v", err)
	}
	if _, err := d.PrepareSessionDeletion(ctx, pgOwner, w.Journal.ID); err != nil {
		t.Fatal(err)
	}
	if err := d.FinalizeSessionDeletion(ctx, other, w.Journal.ID); !errors.Is(err, workspace.ErrNotFound) {
		t.Fatalf("other owner recovery returned %v", err)
	}
	if _, err := d.AcceptRun(context.Background(), nil, other, w.Journal.ID, strings.Repeat("c", 16), "task", fixtureQueueLimits); !errors.Is(err, scheduler.ErrPermitLost) && !errors.Is(err, workspace.ErrNotFound) {
		t.Fatalf("other owner access returned %v", err)
	}
}

func TestPostgresConcurrentDeletionHasOneIntent(t *testing.T) {
	d := postgresFixture(t)
	_, w, _, _ := createPGSession(t, d)
	const callers = 12
	var wg sync.WaitGroup
	var created, inProgress int
	var mu sync.Mutex
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := d.PrepareSessionDeletion(context.Background(), pgOwner, w.Journal.ID)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				created++
			case errors.Is(err, ErrDeletionInProgress):
				inProgress++
			default:
				t.Errorf("concurrent deletion returned %v", err)
			}
		}()
	}
	wg.Wait()
	if created != 1 || inProgress != callers-1 {
		t.Fatalf("got %d creators and %d duplicate errors", created, inProgress)
	}
}
