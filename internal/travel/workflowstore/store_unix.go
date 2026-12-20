//go:build (linux && !android) || (darwin && !ios)

package workflowstore

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

const lockName = ".workflowstore.lock"

// Store binds a private directory and its persistent lock to their identities.
// It is safe for concurrent use and holds no open descriptors between calls.
type Store struct {
	dir      string
	dirInfo  os.FileInfo
	lockInfo os.FileInfo
}

// Open opens an explicit existing private directory on a local filesystem.
// It never creates the directory. The directory must be owned by the effective
// user and have mode 0700. Keep the directory and lock file in place while in use.
func Open(dir string) (*Store, error) {
	if !filepath.IsAbs(dir) || strings.Contains("/"+dir+"/", "/../") {
		return nil, fmt.Errorf("%w: expected an absolute directory without parent traversal", errUnsafe)
	}
	s := &Store{dir: canonicalDir(filepath.Clean(dir))}
	root, d, info, err := s.openDir()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	defer d.Close()

	f, lockInfo, err := openPrivate(root, lockName, info)
	if errors.Is(err, os.ErrNotExist) {
		// O_EXCL ensures concurrent Open calls never replace the lock inode.
		f, lockInfo, err = createPrivate(root, lockName, info)
		if errors.Is(err, os.ErrExist) {
			f, lockInfo, err = openPrivate(root, lockName, info)
		} else if err == nil {
			if err = f.Sync(); err == nil {
				err = d.Sync()
			}
		}
	}
	if f != nil {
		defer f.Close()
	}
	if err != nil {
		return nil, fmt.Errorf("workflowstore: initialize lock: %w", err)
	}
	if lockInfo.Size() != 0 {
		return nil, fmt.Errorf("%w: nonempty lock file", errUnsafe)
	}
	s.dirInfo, s.lockInfo = info, lockInfo
	if err := s.checkLock(root, d, f); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) openDir() (*os.Root, *os.File, os.FileInfo, error) {
	info, err := checkedDir(s.dir)
	if err != nil {
		return nil, nil, nil, err
	}
	if s.dirInfo != nil && !os.SameFile(s.dirInfo, info) {
		return nil, nil, nil, fmt.Errorf("%w: directory replaced", errUnsafe)
	}
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return nil, nil, nil, err
	}
	d, err := root.OpenFile(".", syscall.O_DIRECTORY|syscall.O_NONBLOCK, 0)
	if err != nil {
		root.Close()
		return nil, nil, nil, err
	}
	opened, err := d.Stat()
	if err == nil && (!privateDir(opened) || !os.SameFile(info, opened)) {
		err = fmt.Errorf("%w: directory changed while opening", errUnsafe)
	}
	if err == nil {
		err = checkLocal(d)
	}
	if err == nil {
		err = checkPrivateACL(d)
	}
	if err != nil {
		d.Close()
		root.Close()
		return nil, nil, nil, err
	}
	return root, d, opened, nil
}

func checkedDir(dir string) (os.FileInfo, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !privateDir(info) {
		return nil, fmt.Errorf("%w: directory must be owned by the effective user with mode 0700", errUnsafe)
	}
	// Non-sticky shared parents permit other users to replace even a private
	// child. In sticky parents (such as /tmp), each child is trusted-owned.
	for path := dir; path != "/"; {
		path = filepath.Dir(path)
		parent, err := os.Lstat(path)
		if err != nil {
			return nil, err
		}
		st, ok := parent.Sys().(*syscall.Stat_t)
		if !parent.IsDir() || !ok || (st.Uid != 0 && st.Uid != uint32(os.Geteuid())) ||
			(parent.Mode().Perm()&0022 != 0 && parent.Mode()&os.ModeSticky == 0) {
			return nil, fmt.Errorf("%w: untrusted directory ancestor %q", errUnsafe, path)
		}
	}
	return info, nil
}

func privateDir(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uint32(os.Geteuid()) && info.Mode() == os.ModeDir|0700
}

func privateFile(info, dir os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uint32(os.Geteuid()) && st.Nlink == 1 &&
		st.Dev == dir.Sys().(*syscall.Stat_t).Dev && info.Mode() == 0600
}

func openPrivate(root *os.Root, name string, dir os.FileInfo) (*os.File, os.FileInfo, error) {
	before, err := root.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if !privateFile(before, dir) {
		return nil, nil, fmt.Errorf("%w: %q must be a private, unlinked-to regular file", errUnsafe, name)
	}
	// Check the type first and use O_NONBLOCK so a substituted FIFO cannot hang.
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: cannot reopen %q: %v", errUnsafe, name, err)
	}
	opened, err := f.Stat()
	if err == nil && (!privateFile(opened, dir) || !os.SameFile(before, opened)) {
		err = fmt.Errorf("%w: %q changed while opening", errUnsafe, name)
	}
	if err == nil {
		err = checkPrivateACL(f)
	}
	if err == nil {
		err = checkEntry(root, name, dir, opened)
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, opened, nil
}

func createPrivate(root *os.Root, name string, dir os.FileInfo) (*os.File, os.FileInfo, error) {
	f, err := root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, nil, err
	}
	// Use the descriptor to restore owner permissions if a restrictive umask
	// removed them. A competing opener will reject the file until this succeeds.
	if err := f.Chmod(0600); err != nil {
		f.Close()
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil {
		err = checkPrivateACL(f)
	}
	if err == nil {
		err = checkEntry(root, name, dir, info)
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

func checkEntry(root *os.Root, name string, dir, expected os.FileInfo) error {
	actual, err := root.Lstat(name)
	if expected == nil && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || expected == nil || !privateFile(actual, dir) || !os.SameFile(expected, actual) {
		return fmt.Errorf("%w: %q changed", errUnsafe, name)
	}
	return nil
}

func (s *Store) checkLock(root *os.Root, dir, lock *os.File) error {
	info, err := checkedDir(s.dir)
	if err != nil || !os.SameFile(s.dirInfo, info) {
		return fmt.Errorf("%w: directory changed", errUnsafe)
	}
	if err := checkPrivateACL(dir); err != nil {
		return err
	}
	if err := checkEntry(root, lockName, s.dirInfo, s.lockInfo); err != nil {
		return err
	}
	info, err = lock.Stat()
	if err != nil || info.Size() != 0 {
		return fmt.Errorf("%w: lock file changed", errUnsafe)
	}
	return checkPrivateACL(lock)
}

func (s *Store) access(ctx context.Context, key string, write bool, fn func(json.RawMessage) (any, error)) error {
	name, err := recordName(key)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || s.dirInfo == nil {
		return fmt.Errorf("%w: store not open", errUnsafe)
	}
	root, dir, _, err := s.openDir()
	if err != nil {
		// Only a missing record on Read should be treated as absent by callers.
		return fmt.Errorf("%w: cannot open directory: %v", errUnsafe, err)
	}
	defer root.Close()
	defer dir.Close()
	lock, info, err := openPrivate(root, lockName, s.dirInfo)
	if err != nil || !os.SameFile(s.lockInfo, info) || info.Size() != 0 {
		if lock != nil {
			lock.Close()
		}
		return fmt.Errorf("%w: persistent lock changed or unavailable", errUnsafe)
	}
	defer lock.Close() // Closing releases flock, including on panic.
	if err := acquire(ctx, lock, write); err != nil {
		return err
	}
	if err := s.checkLock(root, dir, lock); err != nil {
		return err
	}
	raw, previous, err := readRecord(root, name, s.dirInfo)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	next, err := fn(raw)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !write || next == nil {
		return s.checkLock(root, dir, lock)
	}
	data, err := json.Marshal(next)
	if err != nil {
		return fmt.Errorf("workflowstore: encode record: %w", err)
	}
	if len(data) > maxRecordBytes || !utf8.Valid(data) {
		return errors.New("workflowstore: encoded record exceeds size limit or contains invalid UTF-8")
	}
	return s.commit(ctx, root, dir, lock, name, previous, data)
}

func acquire(ctx context.Context, lock *os.File, write bool) error {
	kind := syscall.LOCK_SH
	if write {
		kind = syscall.LOCK_EX
	}
	var tick *time.Ticker
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := syscall.Flock(int(lock.Fd()), kind|syscall.LOCK_NB)
		switch err {
		case nil:
			return nil
		case syscall.EINTR:
			continue
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EAGAIN {
			return fmt.Errorf("workflowstore: flock: %w", err)
		}
		if tick == nil {
			tick = time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func readRecord(root *os.Root, name string, dir os.FileInfo) (json.RawMessage, os.FileInfo, error) {
	f, info, err := openPrivate(root, name, dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	if info.Size() > maxRecordBytes {
		return nil, nil, errors.New("workflowstore: record exceeds size limit")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxRecordBytes+1))
	if err != nil {
		return nil, nil, fmt.Errorf("workflowstore: read record: %w", err)
	}
	if len(data) > maxRecordBytes {
		return nil, nil, errors.New("workflowstore: record exceeds size limit")
	}
	if !utf8.Valid(data) || !json.Valid(data) {
		return nil, nil, errors.New("workflowstore: invalid JSON record")
	}
	if err := checkEntry(root, name, dir, info); err != nil {
		return nil, nil, err
	}
	return data, info, nil
}

func (s *Store) commit(ctx context.Context, root *os.Root, dir, lock *os.File, name string, previous os.FileInfo, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	temp := ".tmp-" + rand.Text()
	f, info, err := createPrivate(root, temp, s.dirInfo)
	if err != nil {
		return fmt.Errorf("workflowstore: create temporary file: %w", err)
	}
	renamed := false
	defer func() {
		if !renamed {
			_ = root.Remove(temp)
		}
	}()
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return fmt.Errorf("workflowstore: persist temporary file: %w", err)
	}
	if err := s.checkLock(root, dir, lock); err != nil {
		return err
	}
	if err := checkEntry(root, name, s.dirInfo, previous); err != nil {
		return err
	}
	if err := checkEntry(root, temp, s.dirInfo, info); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := root.Rename(temp, name); err != nil {
		return fmt.Errorf("workflowstore: replace record: %w", err)
	}
	renamed = true
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("workflowstore: record renamed but directory sync failed: %w", err)
	}
	return nil
}
