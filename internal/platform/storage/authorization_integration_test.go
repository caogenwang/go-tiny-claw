package storage

import (
	"context"
	"errors"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
)

// Explicit fresh-schema PostgreSQL fixture; unset credentials => skip, not proof.
func TestPostgresSessionAuthorizationBindsOwnerAndProvenance(t *testing.T) {
	d := postgresFixture(t)
	_, w, _, _ := createPGSession(t, d)
	source, err := d.SessionAuthorization(context.Background(), pgOwner, w.Journal.ID)
	if err != nil || source.WorkDir != w.WorkDir || !sameJournal(source.Journal, w.Journal) || source.Model == "" {
		t.Fatal("source not bound", err)
	}
	foreign := auth.Principal{TenantID: pgOwner.TenantID, UserID: "foreign_user"}
	if _, err := d.SessionAuthorization(context.Background(), foreign, w.Journal.ID); !errors.Is(err, workspace.ErrNotFound) {
		t.Fatal("foreign source read", err)
	}
	if _, err := d.SessionAuthorization(context.Background(), pgOwner, "s_missing001"); !errors.Is(err, workspace.ErrNotFound) {
		t.Fatal("absent source changed category", err)
	}
	if _, err := d.pool.ExecContext(context.Background(), `UPDATE `+d.schema+`.web_sessions SET corpus_version='changed' WHERE id=$1`, w.Journal.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SessionAuthorization(context.Background(), pgOwner, w.Journal.ID); !errors.Is(err, workspace.ErrReconcile) {
		t.Fatal("changed provenance accepted", err)
	}
}
