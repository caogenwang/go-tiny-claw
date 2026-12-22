package executor

import (
	"errors"
	"io"
	"os"
	"path/filepath"
)

// The service owner supplies an exclusively managed, private directory. No
// user-facing API or tool may write here. Startup cannot prove ownership of a
// leftover entry, even if it looks empty, so it never adopts or deletes one.
func inspectBusinessRoot(path string) (*os.Root, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || len(path) > 1024 {
		return nil, ErrConfig
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, errors.Join(ErrArtifactsUnconfirmed, err)
	}
	info, err := root.Stat(".")
	if err == nil {
		err = checkBusinessRoot(path, info)
	}
	if err == nil {
		err = emptyBusinessDirectory(root, ".")
	}
	if err != nil {
		return nil, errors.Join(ErrArtifactsUnconfirmed, err, root.Close())
	}
	return root, nil // Pin startup identity until Executor.Close joins all work.
}

func privateBusinessDirectory(info os.FileInfo) bool {
	return info.IsDir() && info.Mode().Perm() == 0700 && info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) == 0
}

func checkBusinessRoot(path string, expected os.FileInfo) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !privateBusinessDirectory(info) || !os.SameFile(info, expected) {
		return ErrArtifactsUnconfirmed
	}
	return nil
}

func emptyBusinessDirectory(root *os.Root, name string) error {
	dir, err := root.Open(name)
	if err != nil {
		return err
	}
	names, readErr := dir.Readdirnames(1)
	closeErr := dir.Close()
	if len(names) != 0 || readErr == nil {
		return errors.Join(ErrArtifactsUnconfirmed, closeErr)
	}
	if readErr == io.EOF {
		return closeErr
	}
	return errors.Join(readErr, closeErr)
}

func businessPathAbsent(root *os.Root, name string) error {
	_, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return errors.Join(ErrArtifactsUnconfirmed, err)
}

func sameBusinessDirectory(root *os.Root, name string, expected os.FileInfo) error {
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !privateBusinessDirectory(info) || !os.SameFile(info, expected) {
		return ErrArtifactsUnconfirmed
	}
	return nil
}

// A bound allocation either started with a confirmed absent session directory
// or is untrusted. Created paths are checked by identity with directory handles
// kept until cleanup (so inode reuse cannot make a replacement look original).
// Work is stable across stages; trace is unique to this lease. Neither is a
// persistence resource or an exposed artifact.
type businessWorkspace struct {
	root, container, work, trace *os.Root
	path, sid, allocation        string
	rootInfo                     os.FileInfo
}

func openBusinessWorkspace(path string, startupRoot *os.Root, sid, allocation string) (*businessWorkspace, error) {
	expected, err := startupRoot.Stat(".")
	if err != nil {
		return nil, err
	}
	root, err := startupRoot.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	w := &businessWorkspace{root: root, path: path, sid: sid, allocation: allocation, rootInfo: expected}
	if err := w.verifyRoot(); err != nil {
		return nil, errors.Join(err, w.close())
	}
	if err := businessPathAbsent(root, sid); err != nil {
		return nil, errors.Join(err, w.close())
	}
	return w, nil
}

func (w *businessWorkspace) verifyRoot() error {
	info, err := w.root.Stat(".")
	if err != nil {
		return err
	}
	if !privateBusinessDirectory(info) || !os.SameFile(info, w.rootInfo) {
		return ErrArtifactsUnconfirmed
	}
	return checkBusinessRoot(w.path, info)
}

func createBusinessDirectory(parent *os.Root, name string) (*os.Root, error) {
	if err := parent.Mkdir(name, 0700); err != nil {
		return nil, err
	}
	dir, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	if err := verifyBusinessDirectory(parent, name, dir); err != nil {
		return nil, errors.Join(err, dir.Close())
	}
	return dir, nil
}

func verifyBusinessDirectory(parent *os.Root, name string, dir *os.Root) error {
	info, err := dir.Stat(".")
	if err != nil {
		return err
	}
	if !privateBusinessDirectory(info) {
		return ErrArtifactsUnconfirmed
	}
	return sameBusinessDirectory(parent, name, info)
}

func (w *businessWorkspace) prepare() error {
	if err := w.verifyRoot(); err != nil {
		return err
	}
	var err error
	if w.container, err = createBusinessDirectory(w.root, w.sid); err != nil {
		return err
	}
	if w.work, err = createBusinessDirectory(w.container, "work"); err != nil {
		return err
	}
	if w.trace, err = createBusinessDirectory(w.container, w.allocation); err != nil {
		return err
	}
	return w.confirmEmpty()
}

func (w *businessWorkspace) confirmEmpty() error {
	if err := w.verifyRoot(); err != nil {
		return err
	}
	if err := verifyBusinessDirectory(w.root, w.sid, w.container); err != nil {
		return err
	}
	dir, err := w.container.Open(".")
	if err != nil {
		return err
	}
	names, readErr := dir.Readdirnames(3) // At most one excess entry is needed.
	if err := errors.Join(readErr, dir.Close()); err != nil {
		return err
	}
	if len(names) != 2 || (names[0] != "work" || names[1] != w.allocation) && (names[1] != "work" || names[0] != w.allocation) {
		return ErrArtifactsUnconfirmed
	}
	for _, entry := range []struct {
		name string
		dir  *os.Root
	}{{"work", w.work}, {w.allocation, w.trace}} {
		if err := verifyBusinessDirectory(w.container, entry.name, entry.dir); err != nil {
			return err
		}
		if err := emptyBusinessDirectory(entry.dir, "."); err != nil {
			return err
		}
	}
	return nil
}

func (w *businessWorkspace) remove() error {
	if w.container == nil {
		// No execution resource was created: verify fresh absence, do not delete.
		return errors.Join(w.verifyRoot(), businessPathAbsent(w.root, w.sid))
	}
	if err := w.confirmEmpty(); err != nil {
		return err
	}
	// Non-recursive removal only. Unexpected contents fail without deletion;
	// a partial failure retains the lease and all still-present paths.
	for _, entry := range []struct {
		name string
		dir  *os.Root
	}{{"work", w.work}, {w.allocation, w.trace}} {
		if err := verifyBusinessDirectory(w.container, entry.name, entry.dir); err != nil {
			return err
		}
		if err := w.container.Remove(entry.name); err != nil {
			return err
		}
		if err := businessPathAbsent(w.container, entry.name); err != nil {
			return err
		}
	}
	if err := verifyBusinessDirectory(w.root, w.sid, w.container); err != nil {
		return err
	}
	if err := w.root.Remove(w.sid); err != nil {
		return err
	}
	return errors.Join(w.verifyRoot(), businessPathAbsent(w.root, w.sid))
}

func (w *businessWorkspace) close() (err error) {
	for _, dir := range []*os.Root{w.trace, w.work, w.container, w.root} {
		if dir != nil {
			err = errors.Join(err, dir.Close())
		}
	}
	return err
}
