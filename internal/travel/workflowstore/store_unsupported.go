//go:build (!linux || android) && (!darwin || ios)

package workflowstore

import (
	"context"
	"encoding/json"
	"errors"
)

var errUnsupported = errors.New("workflowstore: local storage requires Linux or macOS")

// Store is unavailable on this platform.
type Store struct{}

// Open reports that local storage is unsupported on this platform.
func Open(_ string) (*Store, error) { return nil, errUnsupported }

func (*Store) access(context.Context, string, bool, func(json.RawMessage) (any, error)) error {
	return errUnsupported
}
