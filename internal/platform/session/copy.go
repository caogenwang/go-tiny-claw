package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
)

type Limits struct {
	MaxEntries        int
	MaxFileBytes      int64
	MaxWorkspaceBytes int64
	MaxManagedBytes   int64
	MaxWorkspaces     int
}

func DefaultLimits() Limits {
	return Limits{MaxEntries: 1000, MaxFileBytes: 8 << 20, MaxWorkspaceBytes: 32 << 20, MaxManagedBytes: 1 << 30, MaxWorkspaces: 32}
}

func (l Limits) valid() bool {
	return l.MaxEntries > 0 && l.MaxEntries <= 100000 && l.MaxFileBytes > 0 && l.MaxFileBytes <= 1<<30 && l.MaxWorkspaceBytes >= l.MaxFileBytes && l.MaxWorkspaceBytes <= 1<<40 && l.MaxManagedBytes >= l.MaxWorkspaceBytes && l.MaxManagedBytes <= 1<<50 && l.MaxWorkspaces > 0 && l.MaxWorkspaces <= 10000
}

type manifestEntry struct {
	Path      string `json:"path"`
	Directory bool   `json:"directory"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
}

// Fingerprint is an administrator-side publication helper. Publishing must store
// the result in trusted configuration; creation NEVER silently repins a hash.
// The snapshot must already be read-only, audited, and outside platform state.
func Fingerprint(ctx context.Context, directory string, limits Limits) (string, error) {
	return copySnapshot(ctx, directory, "", limits)
}

func copySnapshot(ctx context.Context, source, destination string, limits Limits) (string, error) {
	if !limits.valid() {
		return "", ErrQuota
	}
	info, err := os.Lstat(source)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0222 != 0 {
		return "", ErrCorpusUnavailable
	}
	root, err := os.OpenRoot(source)
	if err != nil {
		return "", err
	}
	defer root.Close()
	after, err := root.Stat(".")
	if err != nil || !os.SameFile(info, after) {
		return "", ErrUnsafePath
	}
	return copySnapshotRoot(ctx, root, destination, limits)
}

func copySnapshotRoot(ctx context.Context, root *os.Root, destination string, limits Limits) (string, error) {
	if !limits.valid() {
		return "", ErrQuota
	}
	info, err := root.Stat(".")
	if err != nil || !info.IsDir() || info.Mode().Perm()&0222 != 0 {
		return "", ErrCorpusUnavailable
	}
	entries := []manifestEntry{}
	var total int64
	// ReadDir returns sorted names; recursive preorder gives a deterministic hash.
	var walk func(string, int) error
	walk = func(dir string, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if depth > 64 {
			return ErrQuota
		}
		file, err := root.Open(dir)
		if err != nil {
			return err
		}
		children, readErr := file.ReadDir(limits.MaxEntries - len(entries) + 1)
		closeErr := file.Close()
		if readErr != nil && !errors.Is(readErr, io.EOF) || closeErr != nil {
			return errors.Join(readErr, closeErr)
		}
		// os.File.ReadDir is filesystem order, unlike os.ReadDir.
		sort.Slice(children, func(i, j int) bool { return children[i].Name() < children[j].Name() })
		if len(children) > limits.MaxEntries-len(entries) {
			return ErrQuota
		}
		for _, child := range children {
			name := filepath.Join(dir, child.Name())
			if forbiddenCorpusPath(name) || len(name) > 4096 {
				return ErrUnsafePath
			}
			stat, err := root.Lstat(name)
			if err != nil {
				return err
			}
			if stat.Mode()&os.ModeSymlink != 0 || stat.Mode().Perm()&0222 != 0 {
				return ErrUnsafePath
			}
			if len(entries) >= limits.MaxEntries {
				return ErrQuota
			}
			entry := manifestEntry{Path: filepath.ToSlash(name), Directory: stat.IsDir()}
			if stat.IsDir() {
				entries = append(entries, entry)
				if destination != "" {
					if err := os.Mkdir(filepath.Join(destination, name), 0700); err != nil {
						return err
					}
				}
				if err := walk(name, depth+1); err != nil {
					return err
				}
				if destination != "" {
					if err := syncDirectory(filepath.Join(destination, name)); err != nil {
						return err
					}
				}
				continue
			}
			if !stat.Mode().IsRegular() || stat.Size() < 0 || stat.Size() > limits.MaxFileBytes || stat.Size() > limits.MaxWorkspaceBytes-total {
				return ErrQuota
			}
			input, err := OpenRegularRead(root, name)
			if err != nil {
				return err
			}
			hash := sha256.New()
			var output *os.File
			var writer io.Writer = hash
			if destination != "" {
				output, err = os.OpenFile(filepath.Join(destination, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
				if err != nil {
					input.Close()
					return err
				}
				writer = io.MultiWriter(hash, output)
			}
			ceiling := min(limits.MaxFileBytes, limits.MaxWorkspaceBytes-total)
			n, copyErr := copyContext(ctx, writer, io.LimitReader(input, ceiling+1))
			final, statErr := input.Stat()
			closeErr := input.Close()
			if output != nil {
				closeErr = errors.Join(closeErr, output.Sync(), output.Close())
			}
			if copyErr != nil || statErr != nil || closeErr != nil {
				return errors.Join(copyErr, statErr, closeErr)
			}
			if n > ceiling || n != stat.Size() || final.Size() != stat.Size() || !final.ModTime().Equal(stat.ModTime()) || !singleLink(final) {
				return ErrCorpusUnavailable
			}
			total += n
			entry.Size, entry.SHA256 = n, hex.EncodeToString(hash.Sum(nil))
			entries = append(entries, entry)
		}
		return nil
	}
	if err := walk(".", 0); err != nil {
		return "", err
	}
	if destination != "" {
		if err := syncDirectory(destination); err != nil {
			return "", err
		}
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

func copyContext(ctx context.Context, w io.Writer, r io.Reader) (int64, error) {
	buf := make([]byte, 32*1024)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		n, err := r.Read(buf)
		if n > 0 {
			written, writeErr := w.Write(buf[:n])
			total += int64(written)
			if writeErr != nil {
				return total, writeErr
			}
			if written != n {
				return total, io.ErrShortWrite
			}
		}
		if errors.Is(err, io.EOF) {
			return total, nil
		}
		if err != nil {
			return total, err
		}
	}
}

func syncDirectory(name string) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}
