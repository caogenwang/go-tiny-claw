package storage

import (
	"context"
	"crypto/sha256"
	"database/sql/driver"
	"encoding/hex"
	"time"

	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/jackc/pgx/v5/stdlib"
)

// Channels are database-wide, not schema-qualified. This identifier is safe as
// both a SQL identifier and a literal and fits PostgreSQL's 63-byte limit even
// for the longest allowed schema name. It is not a secret or access control.
func (d *DB) replayChannel() string {
	sum := sha256.Sum256([]byte(d.schema))
	return "claw_replay_" + hex.EncodeToString(sum[:16])
}

// ListenReplay is a blocking service loop. The runtime starts ONE per instance
// and cancels and joins it before closing the pool. Losing the optional hint
// connection does not fail a run or disable the independent polling fallback.
// Callbacks must be bounded, local wakeups; no DB/network calls or data delivery.
func (d *DB) ListenReplay(ctx context.Context, wake func(string), resync func()) {
	d.listenReplay(ctx, wake, func(uint32) { resync() })
}

func (d *DB) listenReplay(ctx context.Context, wake func(string), listening func(uint32)) {
	const minimum = 250 * time.Millisecond
	delay := minimum
	channel := d.replayChannel()
	for ctx.Err() == nil {
		// A single reserved pool connection, no transaction while waiting. A
		// setup timeout must not become the lifetime of the LISTEN session.
		op, cancel := d.operation(ctx)
		conn, err := d.pool.Conn(op)
		cancel()
		if err == nil {
			started := time.Now()
			var cleanup <-chan struct{}
			_ = conn.Raw(func(raw any) error {
				// Always discard the physical session, including ambiguous LISTEN
				// results. Never return a subscribed socket to ordinary SQL users.
				driverConn, ok := raw.(*stdlib.Conn)
				if !ok {
					return driver.ErrBadConn
				}
				c := driverConn.Conn()
				cleanup = c.PgConn().CleanupDone()
				op, cancel := d.operation(ctx)
				_, err := c.Exec(op, "LISTEN "+channel)
				cancel()
				if err == nil && ctx.Err() == nil {
					listening(c.PgConn().PID()) // LISTEN already committed. Re-read active cursors.
					for ctx.Err() == nil {
						n, err := c.WaitForNotification(ctx)
						if err != nil {
							break
						}
						if n.Channel == channel && workspace.ValidSessionID(n.Payload) {
							wake(n.Payload)
						}
					}
				}
				return driver.ErrBadConn
			})
			_ = conn.Close() // Raw(ErrBadConn) already discarded the session.
			if cleanup != nil {
				<-cleanup
			} // pgx can finish socket cleanup asynchronously.
			if time.Since(started) >= 5*time.Second {
				delay = minimum
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, 5*time.Second)
	}
}
