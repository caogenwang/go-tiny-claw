// Package builtin contains the reviewed skills distributed with the application.
package builtin

import "embed"

//go:embed architecture-outline/SKILL.md
var files embed.FS

// Files returns a read-only filesystem independent of the process directory.
func Files() embed.FS { return files }
