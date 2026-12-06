package session

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"
)

var ErrUnsafePath = errors.New("workspace path denied")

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

// OpenRegularRead performs a no-link component check, checks the opened inode,
// and refuses multiply-linked files. os.Root prevents escapes even if a trusted
// host process races the check. This is NOT an OS sandbox against host writers.
func OpenRegularRead(root *os.Root, name string) (*os.File, error) {
	rel, err := RelativeReadPath(name)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	current := ""
	var before os.FileInfo
	for i, part := range parts {
		current = filepath.Join(current, part)
		before, err = root.Lstat(current)
		if err != nil {
			return nil, err
		}
		if before.Mode()&os.ModeSymlink != 0 || i < len(parts)-1 && !before.IsDir() {
			return nil, ErrUnsafePath
		}
	}
	if !before.Mode().IsRegular() || !singleLink(before) {
		return nil, ErrUnsafePath
	}
	file, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	after, err := file.Stat()
	if err != nil || !after.Mode().IsRegular() || !singleLink(after) || !os.SameFile(before, after) {
		file.Close()
		return nil, ErrUnsafePath
	}
	return file, nil
}

func forbiddenCorpusPath(name string) bool {
	for _, part := range strings.Split(strings.ToLower(filepath.ToSlash(name)), "/") {
		if part == ".claw" || part == ".git" || strings.HasPrefix(part, ".env") || part == "id_rsa" || part == "id_ed25519" || strings.HasSuffix(part, ".pem") || strings.HasSuffix(part, ".key") || strings.HasSuffix(part, ".p12") || strings.HasSuffix(part, ".pfx") {
			return true
		}
	}
	return false
}
