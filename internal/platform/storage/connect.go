package storage

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// OpenPool loads credentials from a private regular file OUTSIDE every agent-
// readable root. The caller owns the returned pool and closes it after draining.
// Parse/connect failures are intentionally sanitized; never print the DSN.
func OpenPool(ctx context.Context, dsnFile string, readableRoots []string) (*sql.DB, error) {
	info, err := os.Lstat(dsnFile)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 16384 {
		return nil, errors.New("PostgreSQL credentials must be a private regular file")
	}
	path, err := filepath.Abs(dsnFile)
	if err != nil {
		return nil, errors.New("invalid PostgreSQL credential path")
	}
	// Resolve parent aliases before walking inode ancestors. A symlink outside a
	// readable root may point deep inside it, so walking the lexical alias path
	// would skip the real root ancestor. Keep the final component unresolved:
	// Lstat above must still reject a credential-file symlink.
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return nil, errors.New("invalid PostgreSQL credential path")
	}
	path = filepath.Join(parent, filepath.Base(path))
	for _, root := range readableRoots {
		rootInfo, err := os.Stat(root)
		if err != nil || !rootInfo.IsDir() {
			return nil, errors.New("invalid agent-readable root")
		}
		// Compare inode ancestry, including filesystem aliases, not just strings.
		for ancestor := filepath.Dir(path); ; ancestor = filepath.Dir(ancestor) {
			ancestorInfo, err := os.Stat(ancestor)
			if err != nil || os.SameFile(rootInfo, ancestorInfo) {
				return nil, errors.New("PostgreSQL credentials overlap agent-readable storage")
			}
			if filepath.Dir(ancestor) == ancestor {
				break
			}
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot open PostgreSQL credentials")
	}
	after, statErr := f.Stat()
	if statErr != nil || !os.SameFile(info, after) {
		f.Close()
		return nil, errors.New("PostgreSQL credentials changed while opening")
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, 16385))
	if err := errors.Join(readErr, f.Close()); err != nil || len(raw) > 16384 {
		return nil, errors.New("cannot read PostgreSQL credentials")
	}
	cfg, err := pgx.ParseConfig(strings.TrimSpace(string(raw)))
	if err != nil {
		return nil, errors.New("invalid PostgreSQL connection configuration")
	}
	ip := net.ParseIP(cfg.Host)
	local := ip != nil && ip.IsLoopback()
	if cfg.TLSConfig == nil && !local || cfg.TLSConfig != nil && cfg.TLSConfig.InsecureSkipVerify {
		return nil, errors.New("PostgreSQL requires verified TLS outside explicit loopback")
	}
	for _, fallback := range cfg.Fallbacks {
		fallbackIP := net.ParseIP(fallback.Host)
		fallbackLocal := fallbackIP != nil && fallbackIP.IsLoopback()
		if fallback.TLSConfig == nil && !fallbackLocal || fallback.TLSConfig != nil && fallback.TLSConfig.InsecureSkipVerify {
			return nil, errors.New("unsafe PostgreSQL TLS fallback")
		}
	}
	cfg.ConnectTimeout = 5 * time.Second
	// Runtime operations also supply deadlines. Server limits stop idle or lock-
	// blocked transactions independently; no transaction spans model inference.
	cfg.RuntimeParams["statement_timeout"] = "5000"
	cfg.RuntimeParams["lock_timeout"] = "2000"
	cfg.RuntimeParams["idle_in_transaction_session_timeout"] = "10000"
	pool := stdlib.OpenDB(*cfg)
	pool.SetMaxOpenConns(12)
	pool.SetMaxIdleConns(2)
	pool.SetConnMaxIdleTime(5 * time.Minute)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.PingContext(ctx); err != nil {
		pool.Close()
		return nil, errors.New("PostgreSQL connection unavailable")
	}
	return pool, nil
}
