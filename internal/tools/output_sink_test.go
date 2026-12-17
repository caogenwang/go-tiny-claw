package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

func noDefaultOutput(t *testing.T, root string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(root, ".claw")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("default output directory touched: %v", err)
	}
}

func TestOutputSinkPreservesShortAndStoresFullSuccessfulOrFailedOutput(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "tool_failure"}[failed], func(t *testing.T) {
			root := t.TempDir()
			full := strings.Repeat("中文输出\n", 2000)
			var saved string
			calls := 0
			r := NewRegistryWithOutput(root, func(ctx context.Context, name, output string) (string, error) {
				calls++
				if ctx.Err() != nil || name != "read_file" {
					return "", errors.New("sink received wrong context/tool")
				}
				saved = output
				return "artifact:test-output", nil
			})
			tool := &stubTool{name: "read_file", output: "short"}
			r.Register(tool)
			call := schema.ToolCall{ID: "c1", Name: tool.name}
			short := r.Execute(t.Context(), call)
			if short.Output != "short" || short.IsError || calls != 0 {
				t.Fatal("short output used storage", short, calls)
			}
			tool.output = strings.Repeat("中", 2666) + "ab" // Exactly 8000 bytes.
			boundary := r.Execute(t.Context(), call)
			if boundary.Output != tool.output || boundary.IsError || calls != 0 {
				t.Fatal("inline boundary invoked storage", boundary.ErrorKind, calls)
			}
			tool.output = full
			want := full
			if failed {
				tool.err = errkind.Errorf(errkind.NotFound, "source missing")
				want += "\nsource missing"
			}
			res := r.Execute(t.Context(), call)
			if res.ArtifactRef != "artifact:test-output" || saved != want || calls != 1 || res.IsError != failed || (failed && res.ErrorKind != errkind.NotFound) {
				t.Fatal("full output or error classification changed", res.ErrorKind, calls)
			}
			if !utf8.ValidString(res.Output) || !strings.HasPrefix(res.Output, truncateAtBoundary(want, maxInlineBytes)) || !strings.Contains(res.Output, "artifact:test-output") || strings.Contains(res.Output, "sed -n") || len(res.Output) > maxInlineBytes+1024 {
				t.Fatal("preview/reference is wrong or unbounded")
			}
			noDefaultOutput(t, root)
		})
	}
}

func TestOutputSinkFailureAndInvalidReferencesNeverFallbackOrExposeError(t *testing.T) {
	for _, mode := range []string{"error", "empty", "long", "newline", "nul", "control", "invalid_utf8"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			calls := 0
			r := NewRegistryWithOutput(root, func(context.Context, string, string) (string, error) {
				calls++
				switch mode {
				case "error":
					return "artifact:unconfirmed", errors.New("synthetic-secret /private/synthetic-path")
				case "empty":
					return "", nil
				case "long":
					return strings.Repeat("a", 513), nil
				case "newline":
					return "artifact:a\ninjected", nil
				case "nul":
					return "artifact:a\x00", nil
				case "control":
					return "artifact:a\x1b", nil
				default:
					return "artifact:\xff", nil
				}
			})
			r.Register(&stubTool{name: "read_file", output: strings.Repeat("a", maxInlineBytes+1)})
			res := r.Execute(t.Context(), schema.ToolCall{ID: "c1", Name: "read_file"})
			if res.ArtifactRef != "" || !res.IsError || res.ErrorKind != errkind.Internal || calls != 1 || !strings.Contains(res.Output, "全文产物保存未确认") {
				t.Fatal("failure not explicit", res.ErrorKind, calls)
			}
			for _, sensitive := range []string{"synthetic-secret", "/private/", "artifact:", "injected"} {
				if strings.Contains(res.Output, sensitive) {
					t.Fatalf("unconfirmed reference or raw error exposed: %s", sensitive)
				}
			}
			noDefaultOutput(t, root)
		})
	}
}

func TestOutputSinkCancellationAndLateSuccessAreNotStorageACKs(t *testing.T) {
	for _, mode := range []string{"already_canceled", "late_success", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if mode == "already_canceled" {
				cancel()
			}
			calls := 0
			r := NewRegistryWithOutput(root, func(context.Context, string, string) (string, error) {
				calls++
				if mode == "deadline" {
					return "", context.DeadlineExceeded
				}
				cancel()
				return "artifact:late", nil
			})
			r.Register(&stubTool{name: "read_file", output: strings.Repeat("a", maxInlineBytes+1)})
			res := r.Execute(ctx, schema.ToolCall{ID: "c1", Name: "read_file"})
			kind := errkind.Canceled
			if mode == "deadline" {
				kind = errkind.Timeout
			}
			if res.ArtifactRef != "" || !res.IsError || res.ErrorKind != kind || strings.Contains(res.Output, "artifact:") || (mode == "already_canceled" && calls != 0) || (mode != "already_canceled" && calls != 1) {
				t.Fatal("cancellation became storage success", res.ErrorKind, calls)
			}
			noDefaultOutput(t, root)
		})
	}
}

func TestOutputSinkConcurrentCallsJoinActualStorage(t *testing.T) {
	root := t.TempDir()
	entered, release := make(chan struct{}, 8), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	var returned atomic.Int32
	r := NewRegistryWithOutput(root, func(context.Context, string, string) (string, error) {
		entered <- struct{}{}
		<-release
		returned.Add(1)
		return "artifact:joined", nil
	})
	r.Register(&stubTool{name: "read_file", output: strings.Repeat("a", maxInlineBytes+1)})
	results := make(chan schema.ToolResult, 8)
	for i := 0; i < 8; i++ {
		go func() { results <- r.Execute(t.Context(), schema.ToolCall{ID: "c1", Name: "read_file"}) }()
	}
	for i := 0; i < 8; i++ {
		<-entered
	}
	select {
	case <-results:
		t.Fatal("Execute escaped an active storage operation")
	default:
	}
	unblock()
	for i := 0; i < 8; i++ {
		if res := <-results; res.IsError {
			t.Fatal("joined storage failed", res.ErrorKind)
		}
	}
	if returned.Load() != 8 {
		t.Fatal("actual storage callbacks not joined")
	}
	noDefaultOutput(t, root)
}
