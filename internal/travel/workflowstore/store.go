// Package workflowstore persists small JSON records for local Mock workflows.
package workflowstore

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

const maxRecordBytes = 1 << 20

var errUnsafe = errors.New("workflowstore: unsafe storage")

func recordName(key string) (string, error) {
	if len(key) < 1 || len(key) > 120 {
		return "", fmt.Errorf("%w: invalid key length", errUnsafe)
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || i > 0 && (c == '-' || c == '_') {
			continue
		}
		return "", fmt.Errorf("%w: invalid key character", errUnsafe)
	}
	// Hex keeps different keys distinct even on a case-insensitive volume.
	return hex.EncodeToString([]byte(key)) + ".json", nil
}

// Read decodes the record at key into dst. For a missing record it returns an
// error that matches os.ErrNotExist via errors.Is.
func (s *Store) Read(ctx context.Context, key string, dst any) error {
	return s.access(ctx, key, false, func(raw json.RawMessage) (any, error) {
		if raw == nil {
			return nil, os.ErrNotExist
		}
		if err := json.Unmarshal(raw, dst); err != nil {
			return nil, fmt.Errorf("workflowstore: decode record: %w", err)
		}
		return nil, nil
	})
}

// Update transforms a record under the directory's exclusive lock. If key is
// missing, fn receives nil. A nil next or non-nil error leaves the file alone.
// fn must not call back into the same directory. A typed nil is JSON null, not
// a skipped write. If the final directory sync fails, the new file may already
// be visible even though Update returns an error.
func (s *Store) Update(ctx context.Context, key string, fn func(current json.RawMessage) (next any, err error)) error {
	if fn == nil {
		return errors.New("workflowstore: nil update callback")
	}
	return s.access(ctx, key, true, fn)
}
