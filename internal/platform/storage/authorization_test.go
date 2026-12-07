package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

func TestAuthorizationSourceRequiresOwnerSourceAndImmutableStart(t *testing.T) {
	p := auth.Principal{TenantID: "fixture_tenant", UserID: "fixture_user"}
	for _, mode := range []string{"valid", "owner", "session", "manager", "token", "workdir", "model", "version", "digest", "initial model", "initial path", "initial ID", "format", "bad journal", "bad start", "empty source metadata"} {
		t.Run(mode, func(t *testing.T) {
			s := AuthorizationSource{WorkDir: "/fixture/files", Model: "synthetic_protocol"}
			j := workspace.Journal{ID: "s_fixture001", Owner: p, Manager: "fixture_manager", Token: strings.Repeat("t", 43), CorpusID: "c_fixture001", CorpusVersion: "v1", CorpusSHA256: strings.Repeat("a", 64)}
			initial := session.SessionStart{ID: j.ID, WorkDir: s.WorkDir, Model: s.Model, FormatVersion: session.FormatVersion}
			corpus, version, digest := j.CorpusID, j.CorpusVersion, j.CorpusSHA256
			switch mode {
			case "owner":
				j.Owner.UserID = "foreign"
			case "session":
				j.ID = "s_foreign001"
			case "manager":
				j.Manager = ""
			case "token":
				j.Token = ""
			case "workdir":
				s.WorkDir = "relative"
			case "model":
				s.Model = ""
			case "version":
				version = "changed"
			case "digest":
				digest = "changed"
			case "initial model":
				initial.Model = "changed"
			case "initial path":
				initial.WorkDir = "/foreign/files"
			case "initial ID":
				initial.ID = "s_foreign001"
			case "format":
				initial.FormatVersion++
			case "empty source metadata":
				corpus, j.CorpusID = "", ""
			}
			raw, _ := json.Marshal(j)
			start, _ := json.Marshal(initial)
			if mode == "bad journal" {
				raw = []byte(`{`)
			}
			if mode == "bad start" {
				start = []byte(`null`)
			}
			err := validateAuthorizationSource(&s, p, "s_fixture001", raw, start, corpus, version, digest)
			if mode == "valid" {
				if err != nil || s.Journal != j {
					t.Fatal(err)
				}
			} else if !errors.Is(err, workspace.ErrReconcile) {
				t.Fatal("unproven source accepted", err)
			}
		})
	}
}

func TestSessionAuthorizationRejectsInvalidInputBeforePoolIO(t *testing.T) {
	d, err := New(&sql.DB{}, "claw", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		ctx context.Context
		p   auth.Principal
		sid string
	}{
		{context.Background(), auth.Principal{}, "s_fixture001"},
		{context.Background(), auth.Principal{TenantID: "t", UserID: "u"}, "../foreign"},
		{nil, auth.Principal{TenantID: "t", UserID: "u"}, "s_fixture001"},
	} {
		if got, err := d.SessionAuthorization(tc.ctx, tc.p, tc.sid); got != (AuthorizationSource{}) || !errors.Is(err, workspace.ErrNotFound) {
			t.Fatal("invalid authorization reached pool", err)
		}
	}
}
