package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
)

func TestStartupWorkspacesRejectsBeforePoolIO(t *testing.T) {
	d := &DB{} // Invalid inputs must not touch this deliberately absent pool.
	for _, limit := range []int{0, -1, 10001, 1} {
		if sources, err := d.StartupWorkspaces(context.Background(), nil, limit); sources != nil || !errors.Is(err, workspace.ErrReconcile) {
			t.Fatal("invalid startup reached DB")
		}
	}
	if sources, err := d.StartupWorkspaces(nil, nil, 1); sources != nil || err == nil {
		t.Fatal("nil context accepted")
	}
}

// Explicit fresh test-schema SQL fixture, NOT actual Web startup/restart. Unset
// test credentials skip this entire test rather than simulate SQL acceptance.
func TestPostgresStartupWorkspacesInventoryAndPendingRefusal(t *testing.T) {
	for _, mode := range []string{"complete", "pending", "corrupt_source", "unregistered"} {
		t.Run(mode, func(t *testing.T) {
			d := postgresFixture(t)
			state := filepath.Join(t.TempDir(), "state")
			if err := os.Mkdir(state, 0700); err != nil {
				t.Fatal(err)
			}
			permit, err := scheduler.Acquire(state, "startup_test", "machine_test")
			if err != nil {
				t.Fatal("test permit unavailable")
			}
			defer permit.Close()
			ctx := context.Background()
			if mode != "unregistered" {
				if err := d.StartInstance(ctx, permit); err != nil {
					t.Fatal("fixture instance registration failed")
				}
			}
			_, w, _, _ := createPGSession(t, d) // Explicit session/run SQL fixture.
			switch mode {
			case "pending":
				if _, err := d.BeginCreation(ctx, pgOwner, "startup_pending_key_0001", CreationFingerprint("", "")); err != nil {
					t.Fatal(err)
				}
			case "corrupt_source":
				if _, err := d.pool.ExecContext(ctx, `UPDATE `+d.schema+`.web_sessions SET model='changed_fixture_model' WHERE id=$1`, w.Journal.ID); err != nil {
					t.Fatal(err)
				}
			}
			sources, err := d.StartupWorkspaces(ctx, permit, workspace.DefaultLimits().MaxWorkspaces)
			if mode == "complete" {
				if err != nil || len(sources) != 1 || sources[0].WorkDir != w.WorkDir || !sameJournal(sources[0].Journal, w.Journal) {
					t.Fatal("complete inventory not bound")
				}
				return
			}
			want := workspace.ErrReconcile
			if mode == "pending" {
				want = ErrInProgress
			}
			if mode == "unregistered" {
				want = scheduler.ErrUnknownExecutor
			}
			if sources != nil || !errors.Is(err, want) {
				t.Fatal("uncertain startup exposed partial inventory")
			}
			if mode == "pending" {
				var count int
				if err := d.pool.QueryRowContext(ctx, `SELECT count(*) FROM `+d.schema+`.web_session_creations WHERE response IS NULL`).Scan(&count); err != nil || count != 1 {
					t.Fatal("pending reservation was deleted/adopted")
				}
			}
		})
	}
}
