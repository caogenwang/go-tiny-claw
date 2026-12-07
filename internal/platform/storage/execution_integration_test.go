//go:build linux || darwin

package storage

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	platformrun "github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// Uses the explicit PostgreSQL fixture only. No DSN => skip, not acceptance.
func TestPostgresExecutionStatusBindsAuthorityAndCancellation(t *testing.T) {
	d := postgresFixture(t)
	permit, _ := startedFixture(t, d)
	_, w, _, _ := createPGSession(t, d)
	acceptFixture(t, d, permit, pgOwner, w.Journal.ID, strings.Repeat("p", 16))
	c, err := d.ClaimNext(context.Background(), permit, ExecutionLimits{1, 1})
	if err != nil || c == nil {
		t.Fatal(c, err)
	}
	probe := func(want string) {
		t.Helper()
		status, err := d.ExecutionStatus(context.Background(), permit, c.Owner, c.SessionID, c.Binding)
		if err != nil || status != want {
			t.Fatal(status, err)
		}
	}
	probe(platformrun.Running)
	s, err := d.OpenEventStore(context.Background(), c.Owner, c.SessionID, &c.Binding)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(context.Background(), 1, session.TypeUserMessage, session.UserMessage{Content: "fixture committed input"}); err != nil {
		s.Close()
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	probe(platformrun.Running)
	if _, err := d.CancelRun(context.Background(), c.Owner, c.Binding.RunID); err != nil {
		t.Fatal(err)
	}
	probe(platformrun.CancelRequested)
	wrong := c.Binding
	wrong.Generation = "foreign_generation"
	if _, err := d.ExecutionStatus(context.Background(), permit, c.Owner, c.SessionID, wrong); !errors.Is(err, ErrExecution) {
		t.Fatal("foreign generation probed", err)
	}
	wrongOwner := auth.Principal{TenantID: c.Owner.TenantID, UserID: "foreign_user"}
	if _, err := d.ExecutionStatus(context.Background(), permit, wrongOwner, c.SessionID, c.Binding); !errors.Is(err, workspace.ErrNotFound) {
		t.Fatal("foreign owner probed", err)
	}
	if _, err := d.FinalizeRun(context.Background(), permit, c.Owner, c.SessionID, c.Binding, platformrun.CompletionEvidence{ExecutorStopped: true, CloseConfirmed: true, UserCanceled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ExecutionStatus(context.Background(), permit, c.Owner, c.SessionID, c.Binding); !errors.Is(err, ErrExecution) {
		t.Fatal("terminal execution still authorized", err)
	}
	if err := permit.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ExecutionStatus(context.Background(), permit, c.Owner, c.SessionID, c.Binding); !errors.Is(err, scheduler.ErrPermitLost) {
		t.Fatal("closed permit probed", err)
	}
}
