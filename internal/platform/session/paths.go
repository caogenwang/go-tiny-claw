package session

import (
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

var ErrUnsafePath = tools.ErrUnsafePath

// RelativeReadPath refuses absolute paths, links and platform directories before
// any tool read. os.Root then also confines the actual open at the syscall layer.
func RelativeReadPath(name string) (string, error) {
	name = strings.ReplaceAll(name, "\\", "/")
	if name == "" || strings.ContainsAny(name, ":\x00") || strings.HasPrefix(name, "/") {
		return "", ErrUnsafePath
	}
	name = path.Clean(name)
	if name == "." || name == ".." || strings.HasPrefix(name, "../") || len(name) > 4096 {
		return "", ErrUnsafePath
	}
	parts := strings.Split(name, "/")
	for i := 0; i+1 < len(parts); i++ {
		if strings.EqualFold(parts[i], ".claw") && (strings.EqualFold(parts[i+1], "sessions") || strings.EqualFold(parts[i+1], "traces")) {
			return "", ErrUnsafePath
		}
	}
	return filepath.FromSlash(name), nil
}

// Paths are normalized by the platform before the shared confined open.
func OpenRegularRead(root *os.Root, name string) (*os.File, error) {
	rel, err := RelativeReadPath(name)
	if err != nil {
		return nil, err
	}
	return tools.OpenRegularRead(root, rel)
}

func singleLink(info os.FileInfo) bool { return tools.SingleLink(info) }

func forbiddenCorpusPath(name string) bool {
	for _, part := range strings.Split(strings.ToLower(filepath.ToSlash(name)), "/") {
		if part == ".claw" || part == ".git" || strings.HasPrefix(part, ".env") || part == "id_rsa" || part == "id_ed25519" || strings.HasSuffix(part, ".pem") || strings.HasSuffix(part, ".key") || strings.HasSuffix(part, ".p12") || strings.HasSuffix(part, ".pfx") {
			return true
		}
	}
	return false
}
