package harness

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/observability"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// Pathless adapter backed by a test-only external JSONL resource, not PostgreSQL.
type pathlessStore struct {
	session.Store
	closes         int
	closeErr       error
	endHeads       int
	ended          bool
	postRunReadErr error
}

func (s *pathlessStore) Close() error { s.closes++; return errors.Join(s.Store.Close(), s.closeErr) }
func (s *pathlessStore) Head(ctx context.Context) (int64, error) {
	if s.ended {
		s.endHeads++
		if s.endHeads > 1 && s.postRunReadErr != nil {
			return 0, s.postRunReadErr
		}
	}
	return s.Store.Head(ctx)
}
func (s *pathlessStore) Append(ctx context.Context, expected int64, typ string, data any) (int64, error) {
	seq, err := s.Store.Append(ctx, expected, typ, data)
	if err == nil && typ == session.TypeSessionEnd {
		s.ended = true
		s.endHeads = 0
	}
	return seq, err
}
func pathlessSession(t *testing.T, workDir string) (*session.Session, *pathlessStore) {
	t.Helper()
	f, err := session.CreateFileStore(filepath.Join(t.TempDir(), "authoritative.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	store := &pathlessStore{Store: f}
	s, err := session.StartWithStore(context.Background(), store, "external", workDir, "test-model")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, store
}

func TestRunInjectedStoreAndExternalTraceRoot(t *testing.T) {
	workDir, traceRoot := t.TempDir(), t.TempDir()
	s, store := pathlessSession(t, workDir)
	if s.Path() != "" {
		t.Fatal("pathless adapter has a path")
	}
	res, err := Run(context.Background(), business.Business{}, Options{
		WorkDir: workDir, Model: "test-model", SessionID: "external", Provider: &toolProvider{}, Prompt: "task", TraceDir: traceRoot,
		OpenSession: func(context.Context) (*session.Session, bool, error) { return s, true, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Session != s || !res.Resumed || store.closes != 0 {
		t.Fatal("resource ownership not transferred to caller")
	}
	events, err := s.Events(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := s.Messages(session.DeriveOptions{IncludeSystemPrompt: true})
	if err != nil {
		t.Fatal(err)
	}
	want, err := session.DeriveMessages(events, session.DeriveOptions{IncludeSystemPrompt: true})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(msgs, want) {
		t.Fatal("injected store changed derivation")
	}
	paths, err := filepath.Glob(filepath.Join(traceRoot, ".claw", "traces", "trace_*.json"))
	if err != nil || len(paths) != 1 {
		t.Fatal(paths, err)
	}
	raw, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	var trace observability.Span
	if err := json.Unmarshal(raw, &trace); err != nil {
		t.Fatal(err)
	}
	if trace.Name != "Session" || len(trace.Children) != 1 {
		t.Fatal(trace)
	}
	if _, err := os.Stat(filepath.Join(workDir, ".claw")); !os.IsNotExist(err) {
		t.Fatal("default session or trace directory created", err)
	}
	if err := res.Session.Close(); err != nil {
		t.Fatal(err)
	}
	if err := res.Session.Close(); err != nil || store.closes != 1 {
		t.Fatal(err, store.closes)
	}
}

func TestInjectedSessionFactoryFailureClosesResource(t *testing.T) {
	for _, mode := range []string{"error", "mismatch", "nil"} {
		t.Run(mode, func(t *testing.T) {
			workDir := t.TempDir()
			s, store := pathlessSession(t, workDir)
			factoryErr, closeErr := errors.New("factory failure"), errors.New("close failure")
			store.closeErr = closeErr
			res, err := Run(context.Background(), business.Business{}, Options{
				WorkDir: workDir, Model: "test-model", SessionID: "external", Provider: &toolProvider{},
				OpenSession: func(context.Context) (*session.Session, bool, error) {
					switch mode {
					case "error":
						return s, false, factoryErr
					case "mismatch":
						s.ID = "other"
						return s, false, nil
					default:
						return nil, false, nil
					}
				},
			})
			if err == nil || res != nil {
				t.Fatal(res, err)
			}
			if mode != "nil" && (!errors.Is(err, closeErr) || store.closes != 1) {
				t.Fatal(err, store.closes)
			}
			if mode == "error" && !errors.Is(err, factoryErr) {
				t.Fatal(err)
			}
		})
	}
}

type errorProvider struct{ err error }

func (p errorProvider) Generate(context.Context, []schema.Message, []schema.ToolDefinition) (*schema.Message, error) {
	return nil, p.err
}

func TestUsageFailureRetainsRunAndCloseErrors(t *testing.T) {
	workDir := t.TempDir()
	s, store := pathlessSession(t, workDir)
	runErr, readErr, closeErr := errors.New("provider failed"), errors.New("post-run prefix read failed"), errors.New("close failed")
	store.postRunReadErr, store.closeErr = readErr, closeErr
	res, err := Run(context.Background(), business.Business{}, Options{
		WorkDir: workDir, Model: "test-model", SessionID: "external", Provider: errorProvider{runErr}, Prompt: "task",
		OpenSession: func(context.Context) (*session.Session, bool, error) { return s, true, nil },
	})
	if res != nil || !errors.Is(err, runErr) || !errors.Is(err, readErr) || !errors.Is(err, closeErr) || store.closes != 1 {
		t.Fatal(res, err, store.closes)
	}
}
