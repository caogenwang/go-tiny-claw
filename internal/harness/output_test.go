package harness

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/observability"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

type outputTool struct{ full string }

func (o outputTool) Name() string                                             { return "read_file" }
func (o outputTool) Definition() schema.ToolDefinition                        { return schema.ToolDefinition{Name: o.Name()} }
func (o outputTool) Spec() tools.ToolSpec                                     { return tools.ToolSpec{} }
func (o outputTool) Meta() schema.ToolMeta                                    { return schema.ToolMeta{SideEffect: schema.SideEffectRead} }
func (o outputTool) Execute(context.Context, json.RawMessage) (string, error) { return o.full, nil }

func assertNoDefaultArtifacts(t *testing.T, root string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(root, ".claw")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("default artifact path created: %v", err)
	}
}

func TestRunExternalOutputsUseOnlyHooksAndRecordedToolResults(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(map[bool]string{false: "saved", true: "sink_failure"}[failed], func(t *testing.T) {
			root := t.TempDir()
			s, store := pathlessSession(t, root)
			full := strings.Repeat("测试输出\n", 2000)
			var saved string
			var derived *observability.Span
			spillCalls, traceCalls := 0, 0
			res, err := Run(t.Context(), business.Business{Tools: func(string) []tools.BaseTool { return []tools.BaseTool{outputTool{full}} }}, Options{
				WorkDir: root, Model: s.Model, SessionID: s.ID, Prompt: "task",
				Provider:    &toolProvider{tool: "read_file", args: `{}`},
				OpenSession: func(context.Context) (*session.Session, bool, error) { return s, true, nil },
				SpillOutput: func(ctx context.Context, tool, output string) (string, error) {
					spillCalls++
					if ctx.Err() != nil || tool != "read_file" {
						return "", errors.New("wrong storage hook arguments")
					}
					saved = output
					if failed {
						return "", errors.New("synthetic-private-output-error")
					}
					return "artifact:full-output", nil
				},
				TraceOutput: func(ctx context.Context, span *observability.Span) error {
					traceCalls++
					if ctx.Err() != nil {
						return errors.New("cleanup context canceled")
					}
					derived = span
					return nil
				},
			})
			// A tool/result failure alone is not a service-stop signal: the platform
			// adapter must also latch resource faults and stop future model calls.
			if err != nil || res == nil || res.Session != s || store.closes != 0 || saved != full || spillCalls != 1 || traceCalls != 1 {
				t.Fatal("hook invocation or resource ownership changed", err, spillCalls, traceCalls)
			}
			events, err := s.Events(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(derived, observability.DeriveTrace(events)) {
				t.Fatal("trace was not derived from recorded events")
			}
			found := false
			for _, ev := range events {
				if ev.Type != session.TypeToolResult {
					continue
				}
				var result session.ToolResult
				if err := ev.Decode(&result); err != nil {
					t.Fatal(err)
				}
				found = true
				if result.IsError != failed || (failed && result.ErrorKind != errkind.Internal) || strings.Contains(result.Output, "synthetic-private-output-error") || len(result.Output) > 9024 {
					t.Fatal("wrong recorded output evidence")
				}
				if failed && !strings.Contains(result.Output, "全文产物保存未确认") {
					t.Fatal("storage failure silently truncated")
				}
				if !failed && !strings.Contains(result.Output, "artifact:full-output") {
					t.Fatal("reference absent from recorded result")
				}
			}
			if !found {
				t.Fatal("tool result not recorded")
			}
			assertNoDefaultArtifacts(t, root)
			if err := res.Session.Close(); err != nil || store.closes != 1 {
				t.Fatal(err, store.closes)
			}
		})
	}
}

func TestRunTraceOutputFailurePreservesRunErrorAndCallerOwnership(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(map[bool]string{false: "model_stopped", true: "provider_failed"}[failed], func(t *testing.T) {
			root := t.TempDir()
			s, store := pathlessSession(t, root)
			exportErr, runErr := errors.New("trace output failed"), errors.New("provider failed")
			opts := Options{WorkDir: root, Model: s.Model, SessionID: s.ID, Provider: &toolProvider{}, Prompt: "task",
				OpenSession: func(context.Context) (*session.Session, bool, error) { return s, true, nil },
				TraceOutput: func(context.Context, *observability.Span) error { return exportErr },
			}
			if failed {
				opts.Provider = errorProvider{runErr}
			}
			res, err := Run(t.Context(), business.Business{}, opts)
			if !errors.Is(err, exportErr) || (failed && !errors.Is(err, runErr)) || res == nil || res.Session != s || store.closes != 0 {
				t.Fatal("export error swallowed or resource ownership lost", err, store.closes)
			}
			assertNoDefaultArtifacts(t, root)
			if err := res.Session.Close(); err != nil || store.closes != 1 {
				t.Fatal(err, store.closes)
			}
		})
	}
}

func TestRunTraceOutputRejectsConflictingDirectoryBeforeOpen(t *testing.T) {
	opened, exported := 0, 0
	res, err := Run(t.Context(), business.Business{}, Options{
		WorkDir: t.TempDir(), Model: "test-model", SessionID: "external", Provider: &toolProvider{}, TraceDir: t.TempDir(),
		OpenSession: func(context.Context) (*session.Session, bool, error) { opened++; return nil, false, nil },
		TraceOutput: func(context.Context, *observability.Span) error { exported++; return nil },
	})
	if err == nil || res != nil || opened != 0 || exported != 0 {
		t.Fatal("conflicting trace configuration touched resources", err, opened, exported)
	}
}

func TestRunTraceReadFailureDoesNotCallExporterAndRetainsCloseError(t *testing.T) {
	root := t.TempDir()
	s, store := pathlessSession(t, root)
	runErr, readErr, closeErr := errors.New("provider failed"), errors.New("post-run read failed"), errors.New("store close failed")
	store.postRunReadErr, store.closeErr = readErr, closeErr
	exported := 0
	res, err := Run(t.Context(), business.Business{}, Options{
		WorkDir: root, Model: s.Model, SessionID: s.ID, Provider: errorProvider{runErr}, Prompt: "task",
		OpenSession: func(context.Context) (*session.Session, bool, error) { return s, true, nil },
		TraceOutput: func(context.Context, *observability.Span) error { exported++; return nil },
	})
	if res != nil || !errors.Is(err, runErr) || !errors.Is(err, readErr) || !errors.Is(err, closeErr) || !strings.Contains(err.Error(), "读取 trace 事件失败") || exported != 0 || store.closes != 1 {
		t.Fatal("trace read/close evidence lost", err, exported, store.closes)
	}
	assertNoDefaultArtifacts(t, root)
}

func TestRunTraceOutputJoinsCallbackAfterExecutionCancellation(t *testing.T) {
	root := t.TempDir()
	s, store := pathlessSession(t, root)
	type contextKey struct{}
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), contextKey{}, "retained"))
	defer cancel()
	cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	type answer struct {
		result *Result
		err    error
	}
	done := make(chan answer, 1)
	go func() {
		res, err := Run(ctx, business.Business{}, Options{
			WorkDir: root, Model: s.Model, SessionID: s.ID, Provider: errorProvider{context.Canceled}, Prompt: "task",
			OpenSession: func(context.Context) (*session.Session, bool, error) { return s, true, nil },
			TraceOutput: func(cleanup context.Context, span *observability.Span) error {
				if cleanup.Err() != nil || cleanup.Done() != nil || cleanup.Value(contextKey{}) != "retained" || span == nil {
					return errors.New("cleanup context lost values or retained execution cancellation")
				}
				close(entered)
				<-release
				return nil
			},
		})
		done <- answer{res, err}
	}()
	<-entered
	select {
	case <-done:
		t.Fatal("Run escaped a live trace exporter")
	default:
	}
	if store.closes != 0 {
		t.Fatal("Session closed before exporter returned")
	}
	unblock()
	out := <-done
	if !errors.Is(out.err, context.Canceled) || out.result == nil || out.result.Session != s {
		t.Fatal("canceled run or ownership lost", out.err)
	}
	assertNoDefaultArtifacts(t, root)
	if err := out.result.Session.Close(); err != nil || store.closes != 1 {
		t.Fatal(err, store.closes)
	}
}
