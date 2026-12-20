//go:build (linux && !android) || (darwin && !ios)

package workflowstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func privateTestDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func openTestStore(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func recordPath(t *testing.T, dir, key string) string {
	t.Helper()
	name, err := recordName(key)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, name)
}

func TestRoundTrip(t *testing.T) {
	ctx := context.Background()
	dir := privateTestDir(t)
	s := openTestStore(t, dir)
	key := "mock-ledger-001"
	if err := s.Read(ctx, key, new(any)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing read = %v", err)
	}
	if err := s.Update(ctx, key, func(raw json.RawMessage) (any, error) {
		if raw != nil {
			t.Fatalf("missing current = %q", raw)
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Read(ctx, key, new(any)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("nil next created a record: %v", err)
	}

	lockPath := filepath.Join(dir, lockName)
	lockInfo, err := os.Lstat(lockPath)
	if err != nil || lockInfo.Mode() != 0600 || lockInfo.Size() != 0 {
		t.Fatalf("lock info = %v, %v", lockInfo, err)
	}
	type record struct {
		Payload json.RawMessage `json:"payload"`
	}
	if err := s.Update(ctx, key, func(raw json.RawMessage) (any, error) {
		return record{Payload: json.RawMessage(`{ "value": 1 }`)}, nil
	}); err != nil {
		t.Fatal(err)
	}
	path := recordPath(t, dir, key)
	info, err := os.Lstat(path)
	if err != nil || info.Mode() != 0600 || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		t.Fatalf("file info = %v, %v", info, err)
	}
	want := `{"payload":{"value":1}}`
	if b, err := os.ReadFile(path); err != nil || string(b) != want {
		t.Fatalf("on-disk record = %q, %v", b, err)
	}
	s = openTestStore(t, dir)
	var got record
	if err := s.Read(ctx, key, &got); err != nil || string(got.Payload) != `{"value":1}` {
		t.Fatalf("read reopened = %s, %v", got.Payload, err)
	}
	if err := s.Update(ctx, key, func(raw json.RawMessage) (any, error) {
		if string(raw) != want {
			t.Fatalf("update current = %q", raw)
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	unchanged, err := os.Lstat(path)
	if err != nil || !os.SameFile(info, unchanged) {
		t.Fatalf("no-op replaced file: %v", err)
	}
	if err := s.Update(ctx, key, func(json.RawMessage) (any, error) { return (*record)(nil), nil }); err != nil {
		t.Fatal(err)
	}
	replaced, err := os.Lstat(path)
	if err != nil || os.SameFile(info, replaced) {
		t.Fatalf("write did not replace inode: %v", err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "null" {
		t.Fatalf("typed nil = %q, %v", b, err)
	}
	if after, err := os.Lstat(lockPath); err != nil || !os.SameFile(lockInfo, after) {
		t.Fatalf("persistent lock replaced: %v", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 2 {
		t.Fatalf("extra files after commits: %v, %v", entries, err)
	}
}

func TestKeys(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, privateTestDir(t))
	for _, key := range []string{"", ".", "..", "../outside", "a/b", `a\b`, "a.b", "_foo", "-foo", "a\x00b", "a界", strings.Repeat("x", 121)} {
		if err := s.Read(ctx, key, new(any)); !errors.Is(err, errUnsafe) {
			t.Errorf("unsafe read %q: %v", key, err)
		}
		if err := s.Update(ctx, key, func(json.RawMessage) (any, error) {
			t.Fatalf("callback ran for unsafe key %q", key)
			return nil, nil
		}); !errors.Is(err, errUnsafe) {
			t.Errorf("unsafe update %q: %v", key, err)
		}
	}
	for _, key := range []string{"Hotel-A_01", "hotel-a_01", strings.Repeat("a", 120)} {
		if err := s.Update(ctx, key, func(json.RawMessage) (any, error) { return key, nil }); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range []string{"Hotel-A_01", "hotel-a_01", strings.Repeat("a", 120)} {
		var got string
		if err := s.Read(ctx, key, &got); err != nil || got != key {
			t.Fatalf("read(%q) = %q, %v", key, got, err)
		}
	}
}

func TestRejectUnsafeDirectories(t *testing.T) {
	dir := privateTestDir(t)
	parent := filepath.Dir(dir)
	missing := filepath.Join(parent, "missing")
	if _, err := Open(missing); err == nil {
		t.Fatal("accepted missing directory")
	}
	if _, err := os.Lstat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Open created missing directory: %v", err)
	}
	wideDir := filepath.Join(parent, "wide")
	if err := os.Mkdir(wideDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(wideDir, 0750); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(parent, "link")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	aliasChild := filepath.Join(dir, "child")
	if err := os.Mkdir(aliasChild, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(parent, "regular")
	if err := os.WriteFile(file, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	shared := filepath.Join(parent, "shared")
	if err := os.Mkdir(shared, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shared, 0777); err != nil {
		t.Fatal(err)
	}
	sharedChild := filepath.Join(shared, "child")
	if err := os.Mkdir(sharedChild, 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", ".", "relative", dir + "/../state", wideDir, alias, alias + "/", alias + "/child", file, sharedChild} {
		if _, err := Open(path); err == nil {
			t.Errorf("accepted unsafe directory %q", path)
		}
	}
	s := openTestStore(t, dir)
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := s.Read(context.Background(), "missing", new(any)); !errors.Is(err, errUnsafe) {
		t.Fatalf("opened store accepted permission change: %v", err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, dir+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	_ = openTestStore(t, dir)
	if err := s.Read(context.Background(), "missing", new(any)); !errors.Is(err, errUnsafe) {
		t.Fatalf("opened store accepted replacement: %v", err)
	}
}

func TestRejectUnsafeFiles(t *testing.T) {
	ctx := context.Background()
	for label, install := range map[string]func(string, string) error{
		"symlink":          func(path, target string) error { return os.Symlink(target, path) },
		"dangling symlink": func(path, target string) error { return os.Symlink(target+"-missing", path) },
		"hard link":        func(path, target string) error { return os.Link(target, path) },
		"directory":        func(path, _ string) error { return os.Mkdir(path, 0700) },
		"FIFO":             func(path, _ string) error { return syscall.Mkfifo(path, 0600) },
		"public": func(path, _ string) error {
			if err := os.WriteFile(path, []byte(`123`), 0600); err != nil {
				return err
			}
			return os.Chmod(path, 0640)
		},
	} {
		t.Run(label, func(t *testing.T) {
			dir := privateTestDir(t)
			target := filepath.Join(filepath.Dir(dir), "outside")
			if err := os.WriteFile(target, []byte(`123`), 0600); err != nil {
				t.Fatal(err)
			}
			lockPath := filepath.Join(dir, lockName)
			if err := install(lockPath, target); err != nil {
				t.Fatal(err)
			}
			if _, err := Open(dir); !errors.Is(err, errUnsafe) {
				t.Fatalf("unsafe lock accepted: %v", err)
			}
			if err := os.Remove(lockPath); err != nil {
				t.Fatal(err)
			}
			s := openTestStore(t, dir)
			if err := install(recordPath(t, dir, "key"), target); err != nil {
				t.Fatal(err)
			}
			if err := s.Read(ctx, "key", new(int)); !errors.Is(err, errUnsafe) {
				t.Fatalf("unsafe record read: %v", err)
			}
			if err := s.Update(ctx, "key", func(json.RawMessage) (any, error) {
				t.Fatal("callback received unsafe record")
				return nil, nil
			}); !errors.Is(err, errUnsafe) {
				t.Fatalf("unsafe record update: %v", err)
			}
			if got, err := os.ReadFile(target); err != nil || string(got) != "123" {
				t.Fatalf("outside file changed: %q, %v", got, err)
			}
		})
	}
}

func TestReplaceLockWhileUpdating(t *testing.T) {
	dir := privateTestDir(t)
	s := openTestStore(t, dir)
	lock := filepath.Join(dir, lockName)
	err := s.Update(context.Background(), "key", func(json.RawMessage) (any, error) {
		if err := os.Rename(lock, lock+"-old"); err != nil {
			t.Fatal(err)
		}
		_ = openTestStore(t, dir)
		return 1, nil
	})
	if !errors.Is(err, errUnsafe) {
		t.Fatalf("accepted changed lock: %v", err)
	}
	if _, err := os.Lstat(recordPath(t, dir, "key")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("record persisted after lock replacement: %v", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 2 {
		t.Fatalf("left temporary file: %v, %v", entries, err)
	}
}

func TestCorruptAndOversizedRecords(t *testing.T) {
	ctx := context.Background()
	dir := privateTestDir(t)
	s := openTestStore(t, dir)
	for name, raw := range map[string]string{
		"empty": "", "truncated": `{"x":`, "multiple": `{} {}`, "invalid-utf8": "\"\xff\"",
		"oversize": `"` + strings.Repeat("a", maxRecordBytes-1) + `"`,
	} {
		t.Run(name, func(t *testing.T) {
			path := recordPath(t, dir, name)
			if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			if err := s.Read(ctx, name, new(any)); err == nil || errors.Is(err, os.ErrNotExist) {
				t.Fatalf("bad data read: %v", err)
			}
			if err := s.Update(ctx, name, func(json.RawMessage) (any, error) {
				t.Fatal("callback received corrupt record")
				return nil, nil
			}); err == nil || errors.Is(err, os.ErrNotExist) {
				t.Fatalf("bad data update: %v", err)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != raw {
				t.Fatalf("existing bytes changed; length = %d, error = %v", len(got), err)
			}
		})
	}
}

func TestAbortWriteAndSizeBoundary(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, privateTestDir(t))
	full := strings.Repeat("a", maxRecordBytes-2) // Includes two JSON quotes on disk.
	if err := s.Update(ctx, "k", func(json.RawMessage) (any, error) { return full, nil }); err != nil {
		t.Fatal(err)
	}
	callbackErr := errors.New("abort update")
	if err := s.Update(ctx, "k", func(raw json.RawMessage) (any, error) {
		raw[0] = '!' // Mutating the callback's bytes does not affect the file.
		return 1, callbackErr
	}); !errors.Is(err, callbackErr) {
		t.Fatalf("callback error not propagated: %v", err)
	}
	for _, bad := range []any{full + "a", make(chan int), json.RawMessage(`{}` + ` {}`)} {
		if err := s.Update(ctx, "k", func(json.RawMessage) (any, error) { return bad, nil }); err == nil {
			t.Fatal("accepted invalid/oversize encoding")
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := s.Update(cancelled, "k", func(json.RawMessage) (any, error) {
		cancel()
		return 1, nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled update = %v", err)
	}
	var got string
	if err := s.Read(ctx, "k", &got); err != nil || got != full {
		t.Fatalf("record changed after unsuccessful writes: length %d, error %v", len(got), err)
	}
}

func TestLockCancellation(t *testing.T) {
	dir := privateTestDir(t)
	s := openTestStore(t, dir)
	lock, err := os.Open(filepath.Join(dir, lockName))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	for _, access := range []func(context.Context) error{
		func(ctx context.Context) error { return s.Read(ctx, "k", new(any)) },
		func(ctx context.Context) error {
			return s.Update(ctx, "k", func(json.RawMessage) (any, error) {
				t.Fatal("ran callback while lock held")
				return nil, nil
			})
		},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		err := access(ctx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("contended access = %v", err)
		}
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Read(context.Background(), "k", new(any)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("access after release = %v", err)
	}
}

const workerIncrements = 12

func increment(ctx context.Context, s *Store) error {
	return s.Update(ctx, "counter", func(raw json.RawMessage) (any, error) {
		var n int
		if raw != nil {
			if err := json.Unmarshal(raw, &n); err != nil {
				return nil, err
			}
		}
		return n + 1, nil
	})
}

func TestProcessWorker(t *testing.T) {
	dir, ok := os.LookupEnv("GO_TINY_CLAW_WORKFLOWSTORE_TEST_DIR")
	if !ok {
		return
	}
	s := openTestStore(t, dir)
	for range workerIncrements {
		if err := increment(context.Background(), s); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCrossProcessUpdates(t *testing.T) {
	dir := privateTestDir(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	const processes, goroutines = 4, 4
	errCh := make(chan error, processes+goroutines)
	var wg sync.WaitGroup
	for range processes {
		wg.Go(func() {
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestProcessWorker$")
			cmd.Env = append(os.Environ(), "GO_TINY_CLAW_WORKFLOWSTORE_TEST_DIR="+dir)
			if output, err := cmd.CombinedOutput(); err != nil {
				errCh <- fmt.Errorf("worker: %w: %s", err, output)
			}
		})
	}
	s := openTestStore(t, dir)
	for range goroutines {
		wg.Go(func() {
			for range workerIncrements {
				if err := increment(ctx, s); err != nil {
					errCh <- err
					return
				}
			}
		})
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
	var n int
	if err := s.Read(ctx, "counter", &n); err != nil || n != workerIncrements*(processes+goroutines) {
		t.Fatalf("lost increments: got %d, error %v", n, err)
	}
}
