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
	ErrReadOnly = errors.New("read-only event store")
	ErrExecution = errors.New("execution binding is no longer valid")
	ErrIdempotencyConflict = errors.New("idempotency conflict")
	ErrInProgress = errors.New("session creation in progress")
	ErrMigration = errors.New("unsupported or unowned platform schema")
)

//go:embed migrations/001.sql
var migrationOne string

var schemaPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

// DB borrows an externally owned pool. EventStore.Close closes only its handle;
// the application closes the pool after all executions and requests have stopped.
type DB struct {
	pool *sql.DB
	schema string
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
	if err != nil { return err }
	defer tx.Rollback()
	// A transaction-scoped lock serializes only migrations in this schema.
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "go-tiny-claw:web-schema:"+d.schema); err != nil { return err }
	var exists bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname=$1)`, strings.Trim(d.schema, `"`)).Scan(&exists); err != nil { return err }
	if !exists { return ErrMigration }
	var metadata sql.NullString
	if err = tx.QueryRowContext(ctx, `SELECT to_regclass($1)::text`, d.schema+`.web_schema`).Scan(&metadata); err != nil { return err }
	checksum := sha256.Sum256([]byte(migrationOne))
	if metadata.Valid {
		var version int
		var stored string
		if err = tx.QueryRowContext(ctx, `SELECT version, checksum FROM `+d.schema+`.web_schema WHERE singleton=true`).Scan(&version, &stored); err != nil { return errors.Join(ErrMigration, err) }
		if version != 1 || stored != hex.EncodeToString(checksum[:]) { return ErrMigration }
	} else {
		// Plain CREATE (not IF NOT EXISTS) rejects existing names; transaction
		// rollback leaves all pre-existing objects untouched.
		if _, err = tx.ExecContext(ctx, `CREATE TABLE `+d.schema+`.web_schema (singleton boolean PRIMARY KEY CHECK (singleton), version integer NOT NULL, checksum text NOT NULL)`); err != nil { return err }
		if _, err = tx.ExecContext(ctx, strings.ReplaceAll(migrationOne, "{{schema}}", d.schema)); err != nil { return err }
		if _, err = tx.ExecContext(ctx, `INSERT INTO `+d.schema+`.web_schema VALUES (true,1,$1)`, hex.EncodeToString(checksum[:])); err != nil { return err }
	}
	return tx.Commit()
}

func (d *DB) CheckVersion(ctx context.Context) error {
	ctx, cancel := d.operation(ctx)
	defer cancel()
	var version int
	var checksum string
	if err := d.pool.QueryRowContext(ctx, `SELECT version, checksum FROM `+d.schema+`.web_schema WHERE singleton=true`).Scan(&version, &checksum); err != nil { return errors.Join(ErrMigration, err) }
	want := sha256.Sum256([]byte(migrationOne))
	if version != 1 || checksum != hex.EncodeToString(want[:]) { return ErrMigration }
	return nil
}

func (d *DB) AuthorizeSession(ctx context.Context, p auth.Principal, id string) error {
	if !p.Valid() || !workspace.ValidSessionID(id) { return workspace.ErrNotFound }
	ctx, cancel := d.operation(ctx)
	defer cancel()
	var found string
	err := d.pool.QueryRowContext(ctx, `SELECT id FROM `+d.schema+`.web_sessions WHERE id=$1 AND tenant_id=$2 AND user_id=$3`, id, p.TenantID, p.UserID).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) { return workspace.ErrNotFound }
	return err
}

func (d *DB) AuthorizeRun(ctx context.Context, p auth.Principal, id string) error {
	if !p.Valid() || !workspace.ValidRunID(id) { return workspace.ErrNotFound }
	ctx, cancel := d.operation(ctx)
	defer cancel()
	var found string
	err := d.pool.QueryRowContext(ctx, `SELECT r.id FROM `+d.schema+`.web_runs r JOIN `+d.schema+`.web_sessions s ON s.id=r.session_id WHERE r.id=$1 AND s.tenant_id=$2 AND s.user_id=$3`, id, p.TenantID, p.UserID).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) { return workspace.ErrNotFound }
	return err
}

func changed(result sql.Result, err error) error {
	if err != nil { return err }
	n, err := result.RowsAffected()
	if err != nil { return err }
	if n != 1 { return fmt.Errorf("%w: conditional update affected %d rows", ErrExecution, n) }
	return nil
}
