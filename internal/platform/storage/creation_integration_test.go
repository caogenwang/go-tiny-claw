package storage

import (
	"context"
	"os"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
)

func TestPostgresCreationFailureRollsBackMetadataEventAndResponse(t *testing.T) {
	d := postgresFixture(t)
	manager, committed, _, _ := createPGSession(t, d)
	ctx := context.Background()
	key, err := auth.RandomToken()
	if err != nil {
		t.Fatal(err)
	}
	c, err := d.BeginCreation(ctx, pgOwner, key, CreationFingerprint("", ""))
	if err != nil {
		t.Fatal(err)
	}
	pending, err := manager.Prepare(ctx, pgOwner, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.BindCreation(ctx, c, pending.Journal); err != nil {
		t.Fatal(err)
	}
	// Install AFTER Bind. Complete reaches the accepted-response UPDATE only
	// after inserting the session metadata and its initial kernel event.
	_, err = d.pool.Exec(`CREATE FUNCTION ` + d.schema + `.reject_creation_commit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'fixture creation commit failure'; END $$; CREATE TRIGGER reject_creation_commit BEFORE UPDATE ON ` + d.schema + `.web_session_creations FOR EACH ROW EXECUTE FUNCTION ` + d.schema + `.reject_creation_commit()`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.CompleteCreation(ctx, c, pending, "fixture-model", nil, ""); err == nil {
		t.Fatal("creation unexpectedly acknowledged")
	}
	var sessions, events, responses int64
	if err := d.pool.QueryRow(`SELECT (SELECT count(*) FROM `+d.schema+`.web_sessions WHERE id=$1),(SELECT count(*) FROM `+d.schema+`.web_events WHERE session_id=$1),(SELECT count(*) FROM `+d.schema+`.web_session_creations WHERE idempotency_key=$2 AND response IS NOT NULL)`, pending.Journal.ID, key).Scan(&sessions, &events, &responses); err != nil {
		t.Fatal(err)
	}
	if sessions != 0 || events != 0 || responses != 0 {
		t.Fatal("creation partially committed", sessions, events, responses)
	}
	if err := manager.Reconcile(ctx, d.WorkspaceCommitted); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(pending.WorkDir); !os.IsNotExist(err) {
		t.Fatal("owned uncommitted workspace retained after confirmed rollback")
	}
	if _, err := os.Stat(committed.WorkDir); err != nil {
		t.Fatal("compensation deleted an earlier committed workspace")
	}
}
