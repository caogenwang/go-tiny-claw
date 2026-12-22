// Package storage contains platform persistence. It is not part of the kernel.
package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
)

var (
	ErrReadOnly            = errors.New("read-only event store")
	ErrExecution           = errors.New("execution binding is no longer valid")
	ErrIdempotencyConflict = errors.New("idempotency conflict")
	ErrInProgress          = errors.New("session creation in progress")
	ErrMigration           = errors.New("unsupported or unowned platform schema")
)

//go:embed migrations/001.sql
var migrationOne string

//go:embed migrations/002.sql
var migrationTwo string

//go:embed migrations/003.sql
var migrationThree string

//go:embed migrations/004.sql
var migrationFour string

//go:embed migrations/005.sql
var migrationFive string

//go:embed migrations/006.sql
var migrationSix string

//go:embed migrations/007.sql
var migrationSeven string

//go:embed migrations/008.sql
var migrationEight string

//go:embed migrations/009.sql
var migrationNine string

const currentSchemaVersion = 9

// Version 1 retains its original checksum. Later checksums cover the complete
// immutable migration prefix, so altering an older migration is rejected too.
func migrationChecksum(version int) (string, bool) {
	if version < 1 || version > currentSchemaVersion {
		return "", false
	}
	source := migrationOne
	if version >= 2 {
		source += "\n-- go-tiny-claw migration 2 --\n" + migrationTwo
	}
	if version >= 3 {
		source += "\n-- go-tiny-claw migration 3 --\n" + migrationThree
	}
	if version >= 4 {
		source += "\n-- go-tiny-claw migration 4 --\n" + migrationFour
	}
	if version >= 5 {
		source += "\n-- go-tiny-claw migration 5 --\n" + migrationFive
	}
	if version >= 6 {
		source += "\n-- go-tiny-claw migration 6 --\n" + migrationSix
	}
	if version >= 7 {
		source += "\n-- go-tiny-claw migration 7 --\n" + migrationSeven
	}
	if version >= 8 {
		source += "\n-- go-tiny-claw migration 8 --\n" + migrationEight
	}
	if version >= 9 {
		source += "\n-- go-tiny-claw migration 9 --\n" + migrationNine
	}
	sum := sha256.Sum256([]byte(source))
	return hex.EncodeToString(sum[:]), true
}

var schemaPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

// DB borrows an externally owned pool. EventStore.Close closes only its handle;
// the application closes the pool after all executions and requests have stopped.
type DB struct {
	pool    *sql.DB
	schema  string
	timeout time.Duration
}

func New(pool *sql.DB, schema string, timeout time.Duration) (*DB, error) {
	if pool == nil || !schemaPattern.MatchString(schema) || strings.HasPrefix(schema, "pg_") || schema == "public" || timeout <= 0 || timeout > time.Minute {
		return nil, errors.New("invalid PostgreSQL storage configuration")
	}
	return &DB{pool: pool, schema: `"` + schema + `"`, timeout: timeout}, nil
}

func (d *DB) operation(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, d.timeout)
}

// Migrate is EXPLICIT, requires a pre-existing dedicated schema, and never
// creates databases/roles or adopts unrelated tables. DDL and version commit
// together. A normal runtime should call CheckVersion, not Migrate.
func (d *DB) Migrate(ctx context.Context) error {
	ctx, cancel := d.operation(ctx)
	defer cancel()
	tx, err := d.pool.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// A transaction-scoped lock serializes only migrations in this schema.
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "go-tiny-claw:web-schema:"+d.schema); err != nil {
		return err
	}
	var exists bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname=$1)`, strings.Trim(d.schema, `"`)).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return ErrMigration
	}
	var metadata sql.NullString
	if err = tx.QueryRowContext(ctx, `SELECT to_regclass($1)::text`, d.schema+`.web_schema`).Scan(&metadata); err != nil {
		return err
	}
	version := 0
	if metadata.Valid {
		var stored string
		if err = tx.QueryRowContext(ctx, `SELECT version, checksum FROM `+d.schema+`.web_schema WHERE singleton=true`).Scan(&version, &stored); err != nil {
			return errors.Join(ErrMigration, err)
		}
		want, supported := migrationChecksum(version)
		if !supported || stored != want {
			return ErrMigration
		}
	} else {
		// Plain CREATE rejects existing names; rollback preserves existing objects.
		if _, err = tx.ExecContext(ctx, `CREATE TABLE `+d.schema+`.web_schema (singleton boolean PRIMARY KEY CHECK (singleton), version integer NOT NULL, checksum text NOT NULL)`); err != nil {
			return err
		}
	}
	migrations := []string{migrationOne, migrationTwo, migrationThree, migrationFour, migrationFive, migrationSix, migrationSeven, migrationEight, migrationNine}
	expand := strings.NewReplacer("{{schema}}", d.schema, "{{replay_channel}}", d.replayChannel())
	for next := version + 1; next <= currentSchemaVersion; next++ {
		if _, err = tx.ExecContext(ctx, expand.Replace(migrations[next-1])); err != nil {
			return err
		}
		checksum, _ := migrationChecksum(next)
		if next == 1 {
			_, err = tx.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_schema VALUES (true,$1,$2)`, next, checksum)
		} else {
			err = changed(tx.ExecContext(ctx, `UPDATE `+d.schema+`.web_schema SET version=$1,checksum=$2 WHERE singleton=true AND version=$3`, next, checksum, next-1))
		}
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (d *DB) CheckVersion(ctx context.Context) error {
	ctx, cancel := d.operation(ctx)
	defer cancel()
	var version int
	var checksum string
	if err := d.pool.QueryRowContext(ctx, `SELECT version, checksum FROM `+d.schema+`.web_schema WHERE singleton=true`).Scan(&version, &checksum); err != nil {
		return errors.Join(ErrMigration, err)
	}
	want, _ := migrationChecksum(currentSchemaVersion)
	if version != currentSchemaVersion || checksum != want {
		return ErrMigration
	}
	return nil
}

func (d *DB) AuthorizeSession(ctx context.Context, p auth.Principal, id string) error {
	if !p.Valid() || !workspace.ValidSessionID(id) {
		return workspace.ErrNotFound
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	var found string
	err := d.pool.QueryRowContext(ctx, `SELECT id FROM `+d.schema+`.web_sessions WHERE id=$1 AND tenant_id=$2 AND user_id=$3`, id, p.TenantID, p.UserID).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return workspace.ErrNotFound
	}
	return err
}

func (d *DB) AuthorizeRun(ctx context.Context, p auth.Principal, id string) error {
	if !p.Valid() || !workspace.ValidRunID(id) {
		return workspace.ErrNotFound
	}
	ctx, cancel := d.operation(ctx)
	defer cancel()
	var found string
	err := d.pool.QueryRowContext(ctx, `SELECT r.id FROM `+d.schema+`.web_runs r JOIN `+d.schema+`.web_sessions s ON s.id=r.session_id WHERE r.id=$1 AND s.tenant_id=$2 AND s.user_id=$3`, id, p.TenantID, p.UserID).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return workspace.ErrNotFound
	}
	return err
}

func changed(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("%w: conditional update affected %d rows", ErrExecution, n)
	}
	return nil
}
