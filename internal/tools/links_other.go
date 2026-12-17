//go:build !linux && !darwin

package tools

import "os"

// Fail closed until the target platform has an equivalent link-count check.
func SingleLink(os.FileInfo) bool { return false }
