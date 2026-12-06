package main

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/harness"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

func TestRunClosesEveryNonNilResult(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		runErr                          error
		preclose, nilResult, nilSession bool
	}{
		{name: "success"}, {name: "failure", runErr: errors.New("failure")},
		{name: "cancel", runErr: context.Canceled}, {name: "close-failure", preclose: true},
		{name: "nil-result", runErr: errors.New("setup failure"), nilResult: true},
		{name: "nil-session", nilSession: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestChat(t)
			var opened *session.Session
			c.run = func(ctx context.Context, _ business.Business, opts harness.Options) (*harness.Result, error) {
				if opts.MaxTurns <= 0 || opts.MaxTokens <= 0 || opts.MaxDuration <= 0 {
					t.Fatal("unbounded run")
				}
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("missing setup deadline")
				}
				if tc.nilResult {
					return nil, tc.runErr
				}
				if tc.nilSession {
					return &harness.Result{}, tc.runErr
				}
				var err error
				opened, err = session.Start(c.sessionPath(), c.sessionID, c.workDir, c.model)
				if err != nil {
					t.Fatal(err)
				}
				if tc.preclose {
					if err := opened.Close(); err != nil {
						t.Fatal(err)
					}
				}
				return &harness.Result{Session: opened}, tc.runErr
			}
			err := c.doRun(context.Background(), "hello")
			if tc.runErr != nil && !errors.Is(err, tc.runErr) {
				t.Fatalf("lost run error: %v", err)
			}
			if tc.preclose && err == nil {
				t.Fatal("close failure swallowed")
			}
			if !tc.preclose && tc.runErr == nil && err != nil {
				t.Fatal(err)
			}
			if opened != nil && !errors.Is(opened.AppendUserMessage("must fail"), os.ErrClosed) {
				t.Fatal("returned session is still open")
			}
		})
	}
}

func usageEvent(t *testing.T, prompt, completion int) session.Event {
	t.Helper()
	raw, err := json.Marshal(session.AssistantMessage{Usage: &session.Usage{PromptTokens: prompt, CompletionTokens: completion}})
	if err != nil {
		t.Fatal(err)
	}
	return session.Event{Type: session.TypeAssistantMessage, Data: raw}
}

func TestCheckedCumulativeBudget(t *testing.T) {
	first := usageEvent(t, 10, 3)
	second := usageEvent(t, 7, 2)
	end := session.Event{Type: session.TypeSessionEnd, Data: json.RawMessage(`{"usage":{"prompt_tokens":17,"completion_tokens":5}}`)}
	if got, err := checkedTokenLimit([]session.Event{first, second, end}, 100); err != nil || got != 122 {
		t.Fatalf("baseline + allowance=%d err=%v", got, err)
	}
	for _, tc := range []struct {
		events    []session.Event
		allowance int
	}{
		{nil, 0}, {[]session.Event{usageEvent(t, -1, 1)}, 100},
		{[]session.Event{usageEvent(t, math.MaxInt, 0)}, 1},
		{[]session.Event{{Type: session.TypeAssistantMessage, Data: json.RawMessage(`invalid`)}}, 100},
	} {
		if _, err := checkedTokenLimit(tc.events, tc.allowance); err == nil {
			t.Fatal("invalid budget accepted")
		}
	}
}

func TestRunCancelWaitsForCloseAndDoesNotRestartInbox(t *testing.T) {
	c := newTestChat(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	defer func() {
		c.cancelRun()
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	var calls atomic.Int32
	var opened *session.Session
	c.run = func(ctx context.Context, _ business.Business, _ harness.Options) (*harness.Result, error) {
		calls.Add(1)
		var err error
		opened, err = session.Start(c.sessionPath(), c.sessionID, c.workDir, c.model)
		if err != nil {
			return nil, err
		}
		close(entered)
		<-ctx.Done()
		<-release // cancellation requested is not proof of resource closure
		return &harness.Result{Session: opened}, ctx.Err()
	}
	if err := c.start("hello"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("run did not enter")
	}
	if err := c.start("pending"); err != nil {
		t.Fatal(err)
	}
	c.cancelRun()
	c.mu.Lock()
	running := c.running
	done := c.done
	c.mu.Unlock()
	if !running || c.inbox.HasPending() {
		t.Fatal("cancel released execution early or retained pending input")
	}
	if err := c.start("too early"); !errors.Is(err, errCancelPending) {
		t.Fatalf("cancel accepted another run: %v", err)
	}
	close(release)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("cancel did not finish")
	}
	if calls.Load() != 1 || !errors.Is(opened.AppendUserMessage("must fail"), os.ErrClosed) {
		t.Fatal("cancellation restarted input or leaked session")
	}
}

func TestShutdownCancelsRunAndClosesResult(t *testing.T) {
	c := newTestChat(t)
	entered := make(chan struct{})
	var opened *session.Session
	c.run = func(ctx context.Context, _ business.Business, _ harness.Options) (*harness.Result, error) {
		var err error
		opened, err = session.Start(c.sessionPath(), c.sessionID, c.workDir, c.model)
		if err != nil {
			return nil, err
		}
		close(entered)
		<-ctx.Done()
		return &harness.Result{Session: opened}, ctx.Err()
	}
	if err := c.start("hello"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("run did not enter")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(opened.AppendUserMessage("must fail"), os.ErrClosed) {
		t.Fatal("shutdown leaked result")
	}
	if err := c.start("late"); !errors.Is(err, errStopping) {
		t.Fatalf("shutdown accepted run: %v", err)
	}
}

func TestInputAcceptanceBound(t *testing.T) {
	c := newTestChat(t)
	c.running = true
	for i := 0; i < maxLegacyPending; i++ {
		if err := c.start("message"); err != nil {
			t.Fatal(err)
		}
		c.inbox.Drain() // draining cannot replenish the acceptance quota
	}
	if err := c.start("extra"); !errors.Is(err, errPendingFull) {
		t.Fatalf("unbounded input: %v", err)
	}
}

type contextBlockingProvider struct{ entered chan struct{} }

func (p *contextBlockingProvider) Generate(ctx context.Context, _ []schema.Message, _ []schema.ToolDefinition) (*schema.Message, error) {
	select {
	case p.entered <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestRealHarnessCancelAndDurationCloseSession(t *testing.T) {
	for _, durationCase := range []bool{false, true} {
		t.Run(map[bool]string{false: "cancel", true: "duration"}[durationCase], func(t *testing.T) {
			c := newTestChat(t)
			p := &contextBlockingProvider{entered: make(chan struct{}, 1)}
			c.provider = p
			c.limits = defaultRunLimits()
			if durationCase {
				c.limits.duration = 100 * time.Millisecond
			}
			var result *harness.Result
			c.run = func(ctx context.Context, b business.Business, opts harness.Options) (*harness.Result, error) {
				var err error
				result, err = harness.Run(ctx, b, opts)
				return result, err
			}
			if err := c.start("hello"); err != nil {
				t.Fatal(err)
			}
			defer c.cancelRun()
			select {
			case <-p.entered:
			case <-time.After(3 * time.Second):
				t.Fatal("provider not entered")
			}
			if !durationCase {
				c.cancelRun()
			}
			c.mu.Lock()
			done := c.done
			c.mu.Unlock()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("context did not stop the real harness")
			}
			if result == nil || result.Session == nil {
				t.Fatal("missing real harness result")
			}
			if !errors.Is(result.Session.AppendUserMessage("must fail"), os.ErrClosed) {
				t.Fatal("real canceled result leaked")
			}
		})
	}
}

func countWebTestFDs() (int, bool) {
	for _, path := range []string{"/proc/self/fd", "/dev/fd"} {
		if entries, err := os.ReadDir(path); err == nil {
			return len(entries), true
		}
	}
	return 0, false
}

func TestRepeatedRealHarnessRunsDoNotAccumulateResources(t *testing.T) {
	c := newTestChat(t)
	beforeFD, available := countWebTestFDs()
	beforeG := runtime.NumGoroutine()
	for i := 0; i < 20; i++ {
		if err := c.start("hello"); err != nil {
			t.Fatal(err)
		}
		c.mu.Lock()
		done := c.done
		c.mu.Unlock()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("run did not release its worker")
		}
	}
	runtime.GC()
	afterFD, _ := countWebTestFDs()
	if available && afterFD > beforeFD+3 {
		t.Fatalf("FDs accumulated: %d -> %d", beforeFD, afterFD)
	}
	if afterG := runtime.NumGoroutine(); afterG > beforeG+3 {
		t.Fatalf("goroutines accumulated: %d -> %d", beforeG, afterG)
	}
	if !available {
		t.Log("FD inspection unavailable; session-close assertions remain covered")
	}
}
