package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

func TestStorageConfigurationRejectsUnsafeSchema(t *testing.T) {
	for _, name := range []string{"", "public", "pg_catalog", "claw;DROP SCHEMA claw", "Claw", "a.b", strings.Repeat("a", 64)} {
		if _, err := New(&sql.DB{}, name, time.Second); err == nil {
			t.Errorf("accepted schema %q", name)
		}
	}
	if _, err := New(nil, "claw", time.Second); err == nil {
		t.Fatal("accepted nil pool")
	}
	if _, err := New(&sql.DB{}, "claw", 0); err == nil {
		t.Fatal("accepted unbounded I/O")
	}
	if _, err := New(&sql.DB{}, "claw", time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestCreationFingerprintAndJournalEvidence(t *testing.T) {
	if CreationFingerprint("", "") == CreationFingerprint("c_fixture001", "") || CreationFingerprint("", "r_fixture001") == CreationFingerprint("", "r_fixture002") {
		t.Fatal("request fields absent from fingerprint")
	}
	a := workspace.Journal{ID: "s_fixture001", Owner: auth.Principal{TenantID: "one", UserID: "one"}, Manager: "manager", Token: "token"}
	b := a
	b.Ready = true
	if !sameJournal(a, b) {
		t.Fatal("Ready became an ownership fact")
	}
	b.Token = "other"
	if sameJournal(a, b) {
		t.Fatal("mismatched evidence accepted")
	}
}

func TestHandleCancellationAndCloseWithoutPoolIO(t *testing.T) {
	d, _ := New(&sql.DB{}, "claw", time.Second)
	s := &EventStore{db: d, gate: make(chan struct{}, 1)}
	// Hold the gate as another in-flight operation would; canceled methods must
	// not wait for it or attempt to use the zero-value SQL pool.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Head(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := s.ReadAfter(ctx, 0, 1); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := s.Append(ctx, 1, session.TypeUserMessage, session.UserMessage{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	s.gate <- struct{}{}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Head(context.Background()); !errors.Is(err, session.ErrClosed) || !errors.Is(err, os.ErrClosed) {
		t.Fatal(err)
	}
}

func TestSessionDTOHasOnlyContractFields(t *testing.T) {
	raw, err := json.Marshal(SessionDTO{ID: "s_fixture001", CreatedAt: time.Unix(0, 0).UTC()})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if json.Unmarshal(raw, &fields) != nil || len(fields) != 5 || fields["corpus"] != nil || fields["restart_from_run_id"] != nil {
		t.Fatal(string(raw))
	}
	for _, name := range []string{"workdir", "model", "journal", "tenant_id", "user_id"} {
		if _, exists := fields[name]; exists {
			t.Fatal("private field in DTO")
		}
	}
}

func TestCredentialsRejectUnsafeFilesBeforeConnecting(t *testing.T) {
	root := t.TempDir()
	name := filepath.Join(root, "private-dsn")
	if err := os.WriteFile(name, []byte("not a DSN"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenPool(context.Background(), name, []string{root}); err == nil {
		t.Fatal("credentials in readable root accepted")
	}
	if err := os.Chmod(name, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenPool(context.Background(), name, nil); err == nil {
		t.Fatal("public credentials accepted")
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(name, link); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenPool(context.Background(), link, nil); err == nil {
		t.Fatal("symlink credentials accepted")
	}
}
