package session

import (
	"context"
	"errors"
	"fmt"
	"os"
)

var (
	ErrConflict     = errors.New("event sequence conflict")
	// Preserve errors.Is(err, os.ErrClosed) for existing JSONL callers while
	// providing one closed-store sentinel for every backend.
	ErrClosed       = fmt.Errorf("event store closed: %w", os.ErrClosed)
	ErrInvalidRange = errors.New("invalid event range")
	ErrCorrupt      = errors.New("invalid committed event prefix")
)

// Store is bound to one event stream. Head and ReadAfter expose only committed
// events. Append atomically checks expectedSeq and commits expectedSeq+1 before
// acknowledging it. An ambiguous commit is an error, never permission to retry.
// No identity, execution ownership or delivery mechanism belongs in this API.
// The committed prefix is immutable. ReadAfter uses an exclusive afterSeq and
// a positive limit; it returns at most limit consecutive events, or an empty
// slice at Head. Negative/beyond-head cursors and nonpositive limits are errors.
// Implementations must be safe for concurrent use. Remote adapters must bound
// I/O. FileStore checks context between regular-file operations, but cannot
// impose a hard deadline on the operating system's Write/Sync.
type Store interface {
	Head(context.Context) (int64, error)
	ReadAfter(context.Context, int64, int) ([]Event, error)
	Append(context.Context, int64, string, any) (int64, error)
	Close() error
}

const readBatchSize = 256

// FileStore preserves the JSONL backend. It is a single-writer handle, not an
// interprocess lock. Separate handles/processes must not concurrently write it.
type FileStore struct{ log *Log }

func CreateFileStore(path string) (*FileStore, error) {
	l, err := Create(path)
	if err != nil {
		return nil, err
	}
	return &FileStore{log: l}, nil
}

func OpenFileStore(path string) (*FileStore, error) {
	l, err := Open(path)
	if err != nil {
		return nil, err
	}
	return &FileStore{log: l}, nil
}

func (f *FileStore) Path() string { return f.log.Path() }
func (f *FileStore) Close() error { return f.log.Close() }
func (f *FileStore) Head(ctx context.Context) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	f.log.mu.Lock()
	defer f.log.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := f.log.checkLocked(); err != nil {
		return 0, err
	}
	return f.log.seq, nil
}
func (f *FileStore) ReadAfter(ctx context.Context, after int64, limit int) ([]Event, error) {
	return f.log.readAfter(ctx, after, limit)
}
func (f *FileStore) Append(ctx context.Context, expected int64, typ string, data any) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return f.log.appendContext(ctx, &expected, typ, data)
}

var _ Store = (*FileStore)(nil)
