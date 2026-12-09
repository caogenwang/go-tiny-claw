package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	platformrun "github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
)

func TestRunInputAndPermitRejectBeforePoolIO(t *testing.T) {
	d, _ := New(&sql.DB{}, "claw", time.Second)
	limits := QueueLimits{10, 5, 3, 2}
	p := auth.Principal{TenantID: "fixture_tenant", UserID: "fixture_user"}
	for _, prompt := range []string{"", " \t ", strings.Repeat("文", 16385), string([]byte{0xff})} {
		if _, err := d.AcceptRun(context.Background(), nil, p, "s_fixture001", strings.Repeat("k", 16), prompt, limits); !errors.Is(err, ErrRunInput) {
			t.Fatal(err)
		}
	}
	if _, err := d.AcceptRun(context.Background(), nil, p, "s_fixture001", strings.Repeat("k", 16), "task", limits); !errors.Is(err, scheduler.ErrPermitLost) {
		t.Fatal(err)
	}
	if _, err := d.ClaimNext(context.Background(), nil, ExecutionLimits{1, 1}); !errors.Is(err, scheduler.ErrPermitLost) {
		t.Fatal(err)
	}
	if err := d.StartInstance(context.Background(), nil); !errors.Is(err, scheduler.ErrPermitLost) {
		t.Fatal(err)
	}
	if RunFingerprint("task") == RunFingerprint("task ") {
		t.Fatal("prompt was trimmed")
	}
}

func TestMigrationChecksumsRetainVersionOneAndRejectUnknown(t *testing.T) {
	sum := sha256.Sum256([]byte(migrationOne))
	one, ok := migrationChecksum(1)
	if !ok || one != hex.EncodeToString(sum[:]) {
		t.Fatal("version 1 checksum changed")
	}
	two, ok := migrationChecksum(2)
	sum = sha256.Sum256([]byte(migrationOne + "\n-- go-tiny-claw migration 2 --\n" + migrationTwo))
	if !ok || two != hex.EncodeToString(sum[:]) {
		t.Fatal("version 2 checksum changed")
	}
	three, ok := migrationChecksum(3)
	sum = sha256.Sum256([]byte(migrationOne + "\n-- go-tiny-claw migration 2 --\n" + migrationTwo + "\n-- go-tiny-claw migration 3 --\n" + migrationThree))
	if !ok || three != hex.EncodeToString(sum[:]) {
		t.Fatal("version 3 checksum changed")
	}
	if four, ok := migrationChecksum(4); !ok || four == three {
		t.Fatal("version 4 lacks migration prefix")
	}
	for _, version := range []int{-1, 0, currentSchemaVersion + 1} {
		if _, ok := migrationChecksum(version); ok {
			t.Fatal("unknown version", version)
		}
	}
}

func TestAcceptanceRejectsPrivateOrNoncanonicalResponse(t *testing.T) {
	s := platformrun.Snapshot{ID: "r_fixture001", SessionID: "s_fixture001", Version: "1", Status: platformrun.Queued, CreatedAt: time.Unix(1, 0).UTC(), RecordedUsage: platformrun.RecordedUsage{Completeness: "unknown"}}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if err := decodeAcceptance(raw, s.SessionID, s.ID); err != nil {
		t.Fatal(err)
	}
	bad := append([]byte(`{"workdir":"private",`), raw[1:]...)
	if decodeAcceptance(bad, s.SessionID, s.ID) == nil {
		t.Fatal("private response replayed")
	}
	bad = append([]byte(`{"status":"queued",`), raw[1:]...)
	if decodeAcceptance(bad, s.SessionID, s.ID) == nil {
		t.Fatal("duplicate field accepted")
	}
	if decodeAcceptance(raw, "s_another001", s.ID) == nil {
		t.Fatal("wrong resource replayed")
	}
}
