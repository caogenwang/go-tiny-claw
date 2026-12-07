package session

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
)

func TestPlatformReadToolBoundedReadLineSelectionAndCancellation(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "safe.txt"), []byte("一\n二\n三\n"), 0600); err != nil {
		t.Fatal(err)
	}
	tool := NewReadTool(root)
	for _, tc := range []struct{ raw, want string }{
		{`{"path":"safe.txt"}`, "一\n二\n三\n"},
		{`{"path":"safe.txt","start_line":2,"end_line":2}`, "二"},
		{`{"path":"safe.txt","start_line":9}`, ""},
	} {
		if got, err := tool.Execute(context.Background(), json.RawMessage(tc.raw)); err != nil || got != tc.want {
			t.Fatal(got, err)
		}
	}
	for _, raw := range []string{`{`, `{"path":"safe.txt","start_line":-1}`, `{"path":"safe.txt","start_line":3,"end_line":2}`} {
		if got, err := tool.Execute(context.Background(), json.RawMessage(raw)); got != "" || errkind.Of(err) != errkind.InvalidArgs {
			t.Fatal("invalid line input accepted", err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := tool.Execute(ctx, json.RawMessage(`{"path":"safe.txt"}`)); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(root, "large.txt"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(f.Truncate(MaxReadBytes+1), f.Close()); err != nil {
		t.Fatal(err)
	}
	if got, err := tool.Execute(context.Background(), json.RawMessage(`{"path":"large.txt"}`)); got != "" || errkind.Of(err) != errkind.InvalidArgs {
		t.Fatal("oversize read was truncated or accepted", err)
	}
}

func TestPlatformReadToolDirectExecuteCannotBypassWorkspaceBoundary(t *testing.T) {
	base := t.TempDir()
	root, other := filepath.Join(base, "first"), filepath.Join(base, "second")
	for _, dir := range []string{root, other, filepath.Join(root, ".claw", "traces")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	private := filepath.Join(other, "private.txt")
	if err := os.WriteFile(private, []byte("OTHER_SESSION_SENTINEL"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".claw", "traces", "trace.json"), []byte("TRACE_SENTINEL"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(private, filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(private, filepath.Join(root, "hardlink")); err != nil {
		t.Fatal(err)
	}
	tool := NewReadTool(root)
	for _, path := range []string{"../second/private.txt", private, "alias", "hardlink", ".claw/traces/trace.json", "nested/../.ClAw/TrAcEs/trace.json", ".claw\\traces\\trace.json"} {
		raw, _ := json.Marshal(map[string]string{"path": path})
		got, err := tool.Execute(context.Background(), raw)
		if got != "" || errkind.Of(err) != errkind.Denied {
			t.Fatal("direct Execute bypassed confinement", err)
		}
	}
}
