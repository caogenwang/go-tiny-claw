package storage

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
)

func TestExecutionStatusRejectsBeforePoolIO(t *testing.T) {
	d, err := New(&sql.DB{}, "claw", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	p := auth.Principal{TenantID: "fixture_tenant", UserID: "fixture_user"}
	b := RunBinding{RunID: "r_fixture001", DeploymentID: "fixture_deployment", InstanceID: "fixture_instance", Generation: "fixture_generation"}
	for _, tc := range []struct {
		p       auth.Principal
		sid     string
		binding RunBinding
		want    error
	}{
		{auth.Principal{}, "s_fixture001", b, workspace.ErrNotFound},
		{p, "../outside", b, workspace.ErrNotFound},
		{p, "s_fixture001", RunBinding{}, ErrExecution},
		{p, "s_fixture001", b, scheduler.ErrPermitLost},
	} {
		if status, err := d.ExecutionStatus(context.Background(), nil, tc.p, tc.sid, tc.binding); status != "" || !errors.Is(err, tc.want) {
			t.Fatal(status, err)
		}
	}
}
