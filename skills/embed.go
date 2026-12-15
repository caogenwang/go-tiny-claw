// Package builtin contains the reviewed skills distributed with the application.
package builtin

import "embed"

//go:embed architecture-outline/SKILL.md
//go:embed create-image/SKILL.md handdrawn-architecture-visualizer/SKILL.md
//go:embed handdrawn-architecture-visualizer/assets/reference-style.png
var files embed.FS

// Files returns a read-only filesystem independent of the process directory.
func Files() embed.FS { return files }
