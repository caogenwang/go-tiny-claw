package storage

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
)

// Explicit PostgreSQL only; skipped when CLAW_POSTGRES_TEST_DSN_FILE is unset.
// A skip is NOT SQL acceptance.
func TestPostgresReleaseCreationSettlesPendingAndHonorsCommitted(t *testing.T) {
	d := postgresFixture(t)
	ctx := context.Background()
	base := t.TempDir()
	roots := workspace.Roots{Corpora: filepath.Join(base, "corpora"), Workspaces: filepath.Join(base, "workspaces"), State: filepath.Join(base, "state")}
	for _, name := range []string{roots.Corpora, roots.Workspaces, roots.State} {
		if err := os.Mkdir(name, 0700); err != nil {
			t.Fatal(err)
		}
	}
	catalog, _ := workspace.NewCatalog(nil)
	m, err := workspace.NewManager(roots, catalog, workspace.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })

	t.Run("pending_unbound", func(t *testing.T) {
		key, _ := auth.RandomToken()
		c, err := d.BeginCreation(ctx, pgOwner, key, CreationFingerprint("", ""))
		if err != nil {
			t.Fatal(err)
		}
		if committed, err := d.ReleaseCreation(ctx, c, nil); err != nil || committed != nil {
			t.Fatal("unbound pending reservation not released", err)
		}
		if _, err := d.ReleaseCreation(ctx, c, nil); !errors.Is(err, workspace.ErrReconcile) {
			t.Fatal("second release guessed instead of refusing", err)
		}
		// Released key is new: a fresh reservation, not in progress.
		again, err := d.BeginCreation(ctx, pgOwner, key, CreationFingerprint("c_fixture001", ""))
		if err != nil || again.Token == c.Token {
			t.Fatal("released key still reserved", err)
		}
	})

	t.Run("pending_bound", func(t *testing.T) {
		key, _ := auth.RandomToken()
		c, err := d.BeginCreation(ctx, pgOwner, key, CreationFingerprint("", ""))
		if err != nil {
			t.Fatal(err)
		}
		w, err := m.Prepare(ctx, pgOwner, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := d.BindCreation(ctx, c, w.Journal); err != nil {
			t.Fatal(err)
		}
		foreign := w.Journal
		foreign.Token = "wrong"
		if _, err := d.ReleaseCreation(ctx, c, &foreign); !errors.Is(err, workspace.ErrReconcile) {
			t.Fatal("bound journal mismatch released", err)
		}
		if _, err := d.ReleaseCreation(ctx, c, nil); !errors.Is(err, workspace.ErrReconcile) {
			t.Fatal("bound reservation released without its journal", err)
		}
		if committed, err := d.ReleaseCreation(ctx, c, &w.Journal); err != nil || committed != nil {
			t.Fatal(err)
		}
		if err := m.ReleaseUncommitted(ctx, w.Journal); err != nil {
			t.Fatal(err)
		}
		if _, err := d.CompleteCreation(ctx, c, w, "fixture-model", nil, ""); err == nil {
			t.Fatal("released reservation committed later")
		}
	})

	t.Run("committed", func(t *testing.T) {
		key, _ := auth.RandomToken()
		c, err := d.BeginCreation(ctx, pgOwner, key, CreationFingerprint("", ""))
		if err != nil {
			t.Fatal(err)
		}
		w, err := m.Prepare(ctx, pgOwner, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := d.BindCreation(ctx, c, w.Journal); err != nil {
			t.Fatal(err)
		}
		raw, err := d.CompleteCreation(ctx, c, w, "fixture-model", nil, "")
		if err != nil {
			t.Fatal(err)
		}
		committed, err := d.ReleaseCreation(ctx, c, &w.Journal)
		if err != nil || !bytes.Equal(committed, raw) {
			t.Fatal("committed creation was not honored", err)
		}
		if ok, err := d.WorkspaceCommitted(ctx, w.Journal); err != nil || !ok {
			t.Fatal("release removed committed session", err)
		}
		if err := m.Confirm(w.Journal.ID); err != nil {
			t.Fatal(err)
		}
	})
}
