package engine

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/observability"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

func measuredRun(t *testing.T, s *session.Session) observability.RunMetrics {
	t.Helper()
	ev, err := s.Events(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	runs := observability.DeriveRuns(ev)
	if len(runs) != 1 || runs[0].ID == "" || runs[0].Started.IsZero() || runs[0].Ended.Before(runs[0].Started) {
		t.Fatalf("bad run %+v", runs)
	}
	data, err := json.Marshal(runs)
	if err != nil || strings.Contains(string(data), "private-") {
		t.Fatal("unsafe metrics", err)
	}
	return runs[0]
}

type plannedMessages struct{ responses []*schema.Message }

func (p *plannedMessages) Generate(context.Context, []schema.Message, []schema.ToolDefinition) (*schema.Message, error) {
	if len(p.responses) == 0 {
		return nil, errors.New("unexpected call")
	}
	m := p.responses[0]
	p.responses = p.responses[1:]
	return m, nil
}

type orderedTools struct {
	fakeRegistry
	plainReporter
	recorded chan struct{}
}

func (r *orderedTools) OnToolResult(_ context.Context, name, _ string, _ bool) {
	if name == "second" {
		close(r.recorded)
	}
}
func (r *orderedTools) Execute(ctx context.Context, c schema.ToolCall) schema.ToolResult {
	if c.Name == "first" {
		select {
		case <-r.recorded:
		case <-ctx.Done():
			return schema.ToolResult{ToolCallID: c.ID, IsError: true, ErrorKind: errkind.Timeout}
		}
		return schema.ToolResult{ToolCallID: c.ID, Output: "private-output"}
	}
	return schema.ToolResult{ToolCallID: c.ID, IsError: true, ErrorKind: errkind.NotFound}
}

func TestMeasuredOutOfOrderAndRecovery(t *testing.T) {
	s := newTestSession(t, "ordered")
	p := &plannedMessages{responses: []*schema.Message{
		{Role: schema.RoleAssistant, ToolCalls: []schema.ToolCall{
			{ID: "private-a", Name: "first", Arguments: json.RawMessage(`{"key":"private-value"}`)},
			{ID: "private-b", Name: "second", Arguments: json.RawMessage(`{}`)},
		}},
		{Role: schema.RoleAssistant, Content: "private-done"},
	}}
	r := &orderedTools{fakeRegistry: fakeRegistry{specs: map[string]tools.ToolSpec{"first": {}, "second": {}}}, recorded: make(chan struct{})}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := NewAgentEngine(p, r, false).Run(ctx, s, "private-prompt", r); err != nil {
		t.Fatal(err)
	}
	run := measuredRun(t, s)
	if run.Status != "completed" || run.ToolErrors != 1 || len(run.Tools) != 2 || run.Tools[0].Ref != "1.2" || run.Tools[0].Name != "second" || run.Tools[0].Error != errkind.NotFound || run.Tools[1].Ref != "1.1" || run.Tools[1].Status != "success" {
		t.Fatalf("bad pairing: %+v", run)
	}
}

func TestMeasuredSummaryFallback(t *testing.T) {
	for _, fail := range []bool{false, true} {
		s := newTestSession(t, "summary")
		summary := &measuredFixture{n: 1}
		if fail {
			summary.failure = errors.New("private-error")
		}
		r := &bigOutputRegistry{fakeRegistry{specs: map[string]tools.ToolSpec{"noop": {}}}}
		e := NewAgentEngine(&scriptedProvider{toolTurns: 1}, r, false, WithSummaryProvider(summary), WithCompactPolicy(session.CompactPolicy{TriggerTokens: 20, RetainTurns: 1}))
		if err := e.Run(t.Context(), s, "task", nil); err != nil {
			t.Fatal(err)
		}
		run := measuredRun(t, s)
		if run.Status != "completed" || len(run.Models) != 3 || run.Models[1].Phase != "summary" || (run.Models[1].Error != "") != fail {
			t.Fatalf("summary %+v", run)
		}
	}
}

type subRunner struct {
	fakeRegistry
	eng *AgentEngine
}

func (r *subRunner) Execute(ctx context.Context, c schema.ToolCall) schema.ToolResult {
	result, err := r.eng.RunSub(ctx, "private-child", &slowRegistry{}, nil)
	return schema.ToolResult{ToolCallID: c.ID, Output: result, IsError: err != nil}
}
func TestMeasuredChildCalls(t *testing.T) {
	s := newTestSession(t, "parent")
	r := &subRunner{fakeRegistry: fakeRegistry{specs: map[string]tools.ToolSpec{"noop": {}}}}
	r.eng = NewAgentEngine(&scriptedProvider{toolTurns: 2}, r, false)
	if err := r.eng.Run(t.Context(), s, "task", nil); err != nil {
		t.Fatal(err)
	}
	run := measuredRun(t, s)
	if run.ModelCount != 4 || run.ToolCount != 2 || run.ToolErrors != 0 || len(run.Tools) != 1 || run.Tools[0].Children == nil || len(run.Tools[0].Children.Models) != 2 || len(run.Tools[0].Children.Tools) != 1 {
		t.Fatalf("child association %+v", run)
	}
}

func TestMeasuredLimitsAndPreCanceledContext(t *testing.T) {
	s := newTestSession(t, "duration")
	err := NewAgentEngine(&blockingProvider{delay: time.Second}, &slowRegistry{}, false, WithMaxDuration(30*time.Millisecond)).Run(t.Context(), s, "task", nil)
	if !errors.Is(err, ErrBudgetExceeded) || measuredRun(t, s).Reason != "duration_budget" {
		t.Fatal(err)
	}
	s = newTestSession(t, "max")
	err = NewAgentEngine(&scriptedProvider{toolTurns: 2}, &slowRegistry{}, false, WithMaxTurns(1)).Run(t.Context(), s, "task", nil)
	if !errors.Is(err, ErrMaxTurnsExceeded) || measuredRun(t, s).Reason != "max_turns" {
		t.Fatal(err)
	}
	s = newTestSession(t, "canceled")
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(errors.New("private-reason"))
	err = NewAgentEngine(&scriptedProvider{}, &slowRegistry{}, false).Run(ctx, s, "task", nil)
	run := measuredRun(t, s)
	if !errors.Is(err, context.Canceled) || run.Status != "canceled" || run.Turns != 0 || run.ModelCount != 0 {
		t.Fatal(err, run)
	}
}

type failingAppend struct {
	session.Store
	failed bool
	after  int
}

func (f *failingAppend) Append(ctx context.Context, seq int64, typ string, data any) (int64, error) {
	if f.failed {
		f.after++
	}
	if typ == session.TypeAssistantMessage {
		f.failed = true
		return 0, session.ErrConflict
	}
	return f.Store.Append(ctx, seq, typ, data)
}

type streamFixture struct{ failure error }

func (streamFixture) Generate(context.Context, []schema.Message, []schema.ToolDefinition) (*schema.Message, error) {
	return nil, errors.New("unexpected non-streaming call")
}

func (p streamFixture) GenerateStream(_ context.Context, _ []schema.Message, _ []schema.ToolDefinition, onChunk func(string)) (*schema.Message, error) {
	onChunk("private-chunk")
	if p.failure != nil {
		return nil, p.failure
	}
	return &schema.Message{Role: schema.RoleAssistant, Content: "private-chunk", Stop: "stop"}, nil
}

type chunkFixture struct{ plainReporter }

func (r *chunkFixture) OnChunk(_ context.Context, text string) { r.calls = append(r.calls, text) }

func TestMeasuredStreamingTrace(t *testing.T) {
	for _, tc := range []struct {
		stop, reason string
		failure      error
	}{
		{"stop", "normal", nil},
		{"model_error", "model_error", errors.New("private-stream-failure")},
	} {
		t.Run(tc.stop, func(t *testing.T) {
			s := newTestSession(t, "stream")
			reporter := &chunkFixture{}
			err := NewAgentEngine(streamFixture{tc.failure}, &slowRegistry{}, false).Run(t.Context(), s, "task", reporter)
			if !errors.Is(err, tc.failure) || len(reporter.calls) != 1 || reporter.calls[0] != "private-chunk" {
				t.Fatal("unexpected stream delivery", err)
			}
			run := measuredRun(t, s)
			if run.Reason != tc.reason || run.ModelCount != 1 || len(run.Models) != 1 || !run.Models[0].Stream || run.Models[0].Stop != tc.stop {
				t.Fatalf("stream observation %+v", run)
			}
			events, err := s.Events(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			trace := observability.DeriveTrace(events)
			if len(trace.Children) != 1 || len(trace.Children[0].Children) != 1 || trace.Children[0].Children[0].Attributes["streaming"] != true {
				t.Fatalf("stream trace %+v", trace.Children)
			}
		})
	}
}

func TestMeasuredSkippedAndDenied(t *testing.T) {
	for _, tc := range []struct {
		name            string
		registry        tools.Registry
		status          string
		skipped, denied int
	}{
		{"private-missing", tools.NewRegistry(t.TempDir()), "not_executed", 1, 0},
		{"write", &fakeRegistry{specs: map[string]tools.ToolSpec{"write": {SideEffect: true}}}, "denied", 0, 1},
	} {
		t.Run(tc.status, func(t *testing.T) {
			s := newTestSession(t, tc.status)
			p := &scriptedProvider{toolTurns: 1, toolName: tc.name}
			if err := NewAgentEngine(p, tc.registry, false).Run(t.Context(), s, "task", nil); err != nil {
				t.Fatal(err)
			}
			r := measuredRun(t, s)
			if r.ToolCount != 1 || r.ToolSkipped != tc.skipped || r.Denied != tc.denied || r.ToolErrors != 0 || r.Tools[0].Status != tc.status || r.Status != "completed" {
				t.Fatalf("unexpected tool outcome: %+v", r)
			}
			events, err := s.Events(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			state, err := session.DeriveTaskState(events)
			if err != nil || state.NeedsReview() || len(state.Operations) != 1 || state.Operations[0].Status != tc.status {
				t.Fatalf("pre-dispatch failure: %+v, %v", state, err)
			}
		})
	}
}

type blockingTool struct {
	fakeRegistry
	canceled, release chan struct{}
}

func (r *blockingTool) Execute(ctx context.Context, call schema.ToolCall) schema.ToolResult {
	<-ctx.Done()
	close(r.canceled)
	<-r.release
	return schema.ToolResult{ToolCallID: call.ID, IsError: true, ErrorKind: errkind.Canceled}
}

func TestMeasuredCancelWaitsForToolAndRecordsResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestSession(t, "tool-cancel")
		r := &blockingTool{
			fakeRegistry: fakeRegistry{specs: map[string]tools.ToolSpec{"hold": {}}},
			canceled:     make(chan struct{}), release: make(chan struct{}),
		}
		ctx, cancel := context.WithCancel(t.Context())
		p := &scriptedProvider{toolTurns: 1, toolName: "hold"}
		done := make(chan error, 1)
		go func() { done <- NewAgentEngine(p, r, false).Run(ctx, s, "task", nil) }()
		synctest.Wait()
		cancel()
		synctest.Wait()
		select {
		case <-r.canceled:
		default:
			t.Error("tool did not observe cancellation")
		}
		if len(done) != 0 {
			t.Error("run returned before tool exited")
		}
		events, err := s.Events(t.Context())
		if err != nil || len(observability.DeriveRuns(events)) != 0 {
			t.Error("premature completion", err)
		}
		close(r.release)
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("expected cancellation, got %v", err)
		}
		run := measuredRun(t, s)
		if run.Status != "canceled" || run.ToolCount != 1 || run.Tools[0].Status != string(errkind.Canceled) {
			t.Fatalf("cancel evidence %+v", run)
		}
	})
}

func TestMeasuredFailedWriteDoesNotRetry(t *testing.T) {
	file, err := session.CreateFileStore(filepath.Join(t.TempDir(), "store.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	store := &failingAppend{Store: file}
	s, err := session.StartWithStore(t.Context(), store, "test", ".", "test")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	err = NewAgentEngine(&scriptedProvider{}, &slowRegistry{}, false).Run(t.Context(), s, "task", nil)
	if !errors.Is(err, session.ErrConflict) || !store.failed || store.after != 0 {
		t.Fatal(err, store.after)
	}
	events, err := s.Events(t.Context())
	if err != nil || len(observability.DeriveRuns(events)) != 0 {
		t.Fatal("invented completion", err)
	}
}
