//go:build !linux && !darwin

package session

import "os"

// Fail closed until the target platform has an equivalent link-count check.
func singleLink(os.FileInfo) bool { return false }
