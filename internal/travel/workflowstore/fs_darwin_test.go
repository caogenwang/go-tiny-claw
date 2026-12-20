//go:build darwin && !ios

package workflowstore

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestRejectDarwinACL(t *testing.T) {
	addACL := func(t *testing.T, path, perms string, mode os.FileMode) {
		t.Helper()
		if output, err := exec.Command("/bin/chmod", "+a", "everyone allow "+perms, path).CombinedOutput(); err != nil {
			t.Fatalf("set ACL: %v: %s", err, output)
		}
		if info, err := os.Lstat(path); err != nil || info.Mode() != mode {
			t.Fatalf("ACL fixture did not preserve POSIX mode: %v, %v", info, err)
		}
	}
	t.Run("directory", func(t *testing.T) {
		dir := privateTestDir(t)
		addACL(t, dir, "list,search", os.ModeDir|0700)
		if _, err := Open(dir); !errors.Is(err, errUnsafe) {
			t.Fatalf("directory ACL accepted: %v", err)
		}
	})
	t.Run("lock", func(t *testing.T) {
		dir := privateTestDir(t)
		s := openTestStore(t, dir)
		addACL(t, filepath.Join(dir, lockName), "read", 0600)
		if err := s.Read(context.Background(), "key", new(int)); !errors.Is(err, errUnsafe) {
			t.Fatalf("lock ACL accepted: %v", err)
		}
	})
	t.Run("record", func(t *testing.T) {
		dir := privateTestDir(t)
		s := openTestStore(t, dir)
		path := recordPath(t, dir, "key")
		if err := os.WriteFile(path, []byte("1"), 0600); err != nil {
			t.Fatal(err)
		}
		addACL(t, path, "read", 0600)
		if err := s.Read(context.Background(), "key", new(int)); !errors.Is(err, errUnsafe) {
			t.Fatalf("record ACL accepted: %v", err)
		}
	})
}
