//go:build linux || darwin

package scheduler

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func identityOf(t *testing.T, p *Permit) Identity {
	t.Helper()
	var id Identity
	if err := p.Use(context.Background(), func(i Identity) error { id = i; return nil }); err != nil {
		t.Fatal(err)
	}
	return id
}

// TempDir does not guarantee private permissions for its numbered child.
// Only the state directory created here is the process-permit root.
func privatePermitRoot(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestPermitExclusiveAndPersistentIdentity(t *testing.T) {
	root := privatePermitRoot(t)
	p, err := Acquire(root, "fixture-deployment", "fixture-machine")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	first := identityOf(t, p)
	if _, err := Acquire(root, "fixture-deployment", "fixture-machine"); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatal("second holder", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.Use(ctx, func(Identity) error { t.Fatal("canceled callback ran"); return nil }); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Acquire(root, "fixture-deployment", "different-machine"); !errors.Is(err, ErrUnknownExecutor) {
		t.Fatal("unknown machine adopted", err)
	}
	second, err := Acquire(root, "fixture-deployment", "fixture-machine")
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	next := identityOf(t, second)
	if first.LockID != next.LockID || first.Generation == next.Generation || first.InstanceID == next.InstanceID {
		t.Fatal("persistent/runtime identity mismatch")
	}
	if err := p.Use(context.Background(), func(Identity) error { return nil }); !errors.Is(err, ErrPermitLost) {
		t.Fatal(err)
	}
}

func TestPermitRejectsUnsafeRootAndFileReplacement(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := Acquire(root, "deployment", "machine"); !errors.Is(err, ErrPermitLost) {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	p, err := Acquire(root, "deployment", "machine")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	names, err := filepath.Glob(filepath.Join(root, "*.lock"))
	if err != nil || len(names) != 1 {
		t.Fatal(names, err)
	}
	// Rename only this test's own file. A replacement must not be silently adopted.
	if err := os.Rename(names[0], names[0]+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(names[0], []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := p.Use(context.Background(), func(Identity) error { t.Fatal("lost permit used"); return nil }); !errors.Is(err, ErrPermitLost) {
		t.Fatal(err)
	}
}

// Re-exec helper is a test process, not the actual Web app or a model invocation.
func TestPermitChild(t *testing.T) {
	root := os.Getenv("CLAW_PERMIT_TEST_CHILD_ROOT")
	if root == "" {
		return
	}
	p, err := Acquire(root, "child-deployment", "fixture-machine")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	fmt.Fprintln(os.Stdout, "permit-ready")
	_, _ = io.Copy(io.Discard, os.Stdin)
}

func TestPermitRealProcessExitReleasesLock(t *testing.T) {
	root := privatePermitRoot(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPermitChild$")
	cmd.Env = append(os.Environ(), "CLAW_PERMIT_TEST_CHILD_ROOT="+root)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || line != "permit-ready\n" {
		t.Fatal("child failed to acquire", line, err)
	}
	if _, err := Acquire(root, "child-deployment", "fixture-machine"); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatal("cross-process exclusion", err)
	}
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	p, err := Acquire(root, "child-deployment", "fixture-machine")
	if err != nil {
		t.Fatal("lock survived exited process", err)
	}
	defer p.Close()
}
