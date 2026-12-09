package storage

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
)

// Synthetic membership rows only, in a newly created PG schema. Browser tests
// exercise actual workspace creation. Use equal timestamps to test the ID tie.
func TestPostgresOwnedSessionPages(t *testing.T) {
	d := postgresFixture(t)
	ctx := context.Background()
	g := workspace.GrantedSnapshot{PublicCorpus: workspace.PublicCorpus{ID: "c_fixture001", Name: "fixture", Version: "v1"}, SHA256: strings.Repeat("a", 64)}
	add := func(i int, p auth.Principal, ts int64, cid, ver, sha string) {
		t.Helper()
		_, err := d.pool.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_sessions (id,tenant_id,user_id,created_at,workdir,model,journal,corpus_id,corpus_version,corpus_sha256,head_seq) VALUES ($1,$2,$3,$4,'fixture','fixture',''::bytea,$5,$6,$7,1)`, fmt.Sprintf("s_%08d", i), p.TenantID, p.UserID, time.UnixMicro(ts), cid, ver, sha)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, i := range []int{1, 2, 3} {
		add(i, pgOwner, 100, g.ID, g.Version, g.SHA256)
	}
	add(4, pgOwner, 100, "", "", "")
	add(5, pgOwner, 100, g.ID, "old", g.SHA256)
	add(6, pgOwner, 100, g.ID, g.Version, strings.Repeat("b", 64))
	add(7, auth.Principal{TenantID: "other_tenant", UserID: pgOwner.UserID}, 200, "", "", "")
	add(8, auth.Principal{TenantID: pgOwner.TenantID, UserID: "other_user"}, 200, "", "", "")
	grants := []workspace.GrantedSnapshot{g}
	rows, next, err := d.ListSessions(ctx, pgOwner, grants, nil, 2)
	if err != nil || len(rows) != 2 || next == nil || next.ID != "s_00000003" || rows[0].ID != "s_00000004" || rows[0].Corpus != nil || rows[1].Corpus == nil || *rows[1].Corpus != g.PublicCorpus {
		t.Fatal("first page", err)
	}
	add(9, pgOwner, 300, "", "", "")
	if _, err := d.pool.ExecContext(ctx, `UPDATE `+d.schema+`.web_sessions SET recovery_required=true, restart_from_run_id='r_fixture001' WHERE id='s_00000002'`); err != nil {
		t.Fatal(err)
	}
	rows, end, err := d.ListSessions(ctx, pgOwner, grants, next, 100)
	if err != nil || len(rows) != 2 || end != nil || rows[0].ID != "s_00000002" || !rows[0].RecoveryRequired || rows[0].RestartFromRunID == nil || *rows[0].RestartFromRunID != "r_fixture001" || rows[1].ID != "s_00000001" {
		t.Fatal("continuation lost ordering, status or watermark", err)
	}
	rows, end, err = d.ListSessions(ctx, pgOwner, nil, next, 2)
	if err != nil || rows == nil || len(rows) != 0 || end != nil {
		t.Fatal("revoked continuation", err)
	}
	rows, end, err = d.ListSessions(ctx, pgOwner, nil, nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, s := range rows {
		ids = append(ids, s.ID)
	}
	if end != nil || !slices.Equal(ids, []string{"s_00000009", "s_00000004"}) {
		t.Fatal("empty-only visibility")
	}
}

func TestPostgresSessionCreationWatermark(t *testing.T) {
	d := postgresFixture(t)
	manager, first, _, _ := createPGSession(t, d)
	_, second, _, _ := createPGSession(t, d)
	ctx := context.Background()
	// Move only the two fixture timestamps ahead, never the host or PG clock.
	future := time.Now().UTC().Truncate(time.Microsecond).Add(time.Hour)
	if _, err := d.pool.ExecContext(ctx, `UPDATE `+d.schema+`.web_sessions SET created_at=$1 WHERE id IN ($2,$3)`, future, first.Journal.ID, second.Journal.ID); err != nil {
		t.Fatal(err)
	}
	_, old, err := d.ListSessions(ctx, pgOwner, nil, nil, 1)
	if err != nil || old == nil {
		t.Fatal("initial watermark", err)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	var once sync.Once
	release := func() { once.Do(func() { close(start) }); wg.Wait() }
	defer release()
	for range 4 {
		key, err := auth.RandomToken()
		if err != nil {
			t.Fatal(err)
		}
		c, err := d.BeginCreation(ctx, pgOwner, key, CreationFingerprint("", ""))
		if err != nil {
			t.Fatal(err)
		}
		w, err := manager.Prepare(ctx, pgOwner, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := d.BindCreation(ctx, c, w.Journal); err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := d.CompleteCreation(ctx, c, w, "fixture", nil, ""); err != nil {
				t.Error(err)
			}
		}()
	}
	release()
	rows, _, err := d.ListSessions(ctx, pgOwner, nil, nil, 100)
	if err != nil || len(rows) != 6 {
		t.Fatal("fresh list", err)
	}
	for i := 0; i < 4; i++ {
		if !rows[i].CreatedAt.Equal(future.Add(time.Duration(4-i) * time.Microsecond)) {
			t.Fatal("new creations did not strictly advance the owner's watermark")
		}
	}
	tail, next, err := d.ListSessions(ctx, pgOwner, nil, old, 100)
	if err != nil || len(tail) != 1 || next != nil || !tail[0].CreatedAt.Equal(future) {
		t.Fatal("old page mixed in a later creation", err)
	}
}
