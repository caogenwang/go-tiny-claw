package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/engine"
	"github.com/caogenwang/go-tiny-claw/internal/harness"
	"github.com/caogenwang/go-tiny-claw/internal/provider"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

const maxLegacyPending = 32

var (
	errStopping      = errors.New("web stopping")
	errPendingFull   = errors.New("web pending input limit")
	errCancelPending = errors.New("web cancellation pending")
)

type runLimits struct {
	turns    int
	tokens   int
	duration time.Duration
}

func defaultRunLimits() runLimits {
	return runLimits{turns: engine.DefaultMaxTurns, tokens: 32768, duration: 2 * time.Minute}
}

// chat is still the legacy, single local conversation. Ownership and durable runs
// belong to later steps; this step only fixes its lifetime and HTTP boundaries.
type chat struct {
	workDir   string
	sessionID string
	model     string
	thinking  bool
	provider  provider.LLMProvider
	biz       business.Business
	inbox     *engine.Inbox
	rep       *sseReporter
	parent    context.Context
	limits    runLimits
	// Test seam at the existing harness boundary, never a client option.
	run func(context.Context, business.Business, harness.Options) (*harness.Result, error)

	mu              sync.Mutex
	running         bool
	cancel          context.CancelFunc
	done            chan struct{}
	stopping        bool
	cancelRequested bool
	pending         int
}

func (c *chat) start(prompt string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	parent := c.parent
	if parent == nil {
		parent = context.Background()
	}
	if c.stopping || parent.Err() != nil {
		return errStopping
	}
	if c.running {
		if c.cancelRequested {
			return errCancelPending
		}
		if prompt != "" {
			// Conservative per-run acceptance cap; draining the engine inbox does
			// not reset it, so a fast sender cannot replenish it indefinitely.
			if c.pending >= maxLegacyPending {
				return errPendingFull
			}
			c.pending++
			c.inbox.Push(prompt)
		}
		return nil
	}
	ctx, cancel := context.WithCancel(parent)
	c.running, c.cancelRequested, c.pending = true, false, 0
	c.cancel = cancel
	c.done = make(chan struct{})
	go c.runLoop(ctx, cancel, prompt, c.done)
	return nil
}

func (c *chat) runLoop(ctx context.Context, cancel context.CancelFunc, prompt string, done chan struct{}) {
	defer close(done)
	for {
		err := c.doRun(ctx, prompt) // closes the returned session before releasing execution
		c.mu.Lock()
		if err != nil || ctx.Err() != nil || c.cancelRequested || c.stopping {
			c.inbox.Drain() // canceled/failed input must not silently launch another run
		}
		// Keep done notifications ordered ahead of the next run's messages.
		if err != nil {
			logRunError(err)
		}
		c.rep.broadcast(map[string]any{"type": "done", "error": errString(err)})
		cancel()
		c.pending = 0
		if !c.inbox.HasPending() {
			c.running, c.cancel, c.cancelRequested = false, nil, false
			c.mu.Unlock()
			return
		}
		parent := c.parent
		if parent == nil {
			parent = context.Background()
		}
		ctx, cancel = context.WithCancel(parent)
		c.cancel = cancel
		c.mu.Unlock()
		prompt = ""
	}
}

func (c *chat) sessionPath() string {
	return filepath.Join(c.workDir, ".claw", "sessions", c.sessionID+".jsonl")
}

// checkedTokenLimit translates a per-run allowance into the kernel's cumulative
// threshold. Missing usage is not fabricated; this is not a hard billing cap.
func checkedTokenLimit(events []session.Event, allowance int) (int, error) {
	if allowance <= 0 {
		return 0, errors.New("invalid token allowance")
	}
	total := allowance
	for _, ev := range events {
		if ev.Type != session.TypeAssistantMessage {
			continue
		}
		var message session.AssistantMessage
		if err := ev.Decode(&message); err != nil {
			return 0, err
		}
		if message.Usage == nil {
			continue
		}
		for _, n := range []int{message.Usage.PromptTokens, message.Usage.CompletionTokens} {
			if n < 0 || n > math.MaxInt-total {
				return 0, errors.New("invalid or overflowing recorded usage")
			}
			total += n
		}
	}
	return total, nil
}

func (c *chat) doRun(ctx context.Context, prompt string) error {
	limits := c.limits
	if limits == (runLimits{}) {
		limits = defaultRunLimits()
	}
	if limits.turns <= 0 || limits.tokens <= 0 || limits.duration <= 0 {
		return errors.New("invalid web run limits")
	}
	// Also bounds setup and providers that honor context, not just engine turns.
	ctx, cancel := context.WithTimeout(ctx, limits.duration)
	defer cancel()
	events, err := session.Read(c.sessionPath())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	maxTokens, err := checkedTokenLimit(events, limits.tokens)
	if err != nil {
		return err
	}
	run := c.run
	if run == nil {
		run = harness.Run
	}
	result, runErr := run(ctx, c.biz, harness.Options{
		WorkDir: c.workDir, Model: c.model, Provider: c.provider,
		SessionID: c.sessionID, Prompt: prompt, Thinking: c.thinking,
		Reporter: c.rep, Inbox: c.inbox,
		MaxTurns: limits.turns, MaxTokens: maxTokens, MaxDuration: limits.duration,
	})
	// A non-nil Result may accompany an error (including cancellation).
	if result != nil && result.Session != nil {
		if closeErr := result.Session.Close(); closeErr != nil {
			runErr = errors.Join(runErr, fmt.Errorf("close web session: %w", closeErr))
		}
	}
	if runErr == nil {
		runErr = ctx.Err()
	}
	return runErr
}

func (c *chat) cancelRun() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running {
		c.cancelRequested = true
		c.inbox.Drain()
		if c.cancel != nil {
			c.cancel()
		}
	}
}

func (c *chat) shutdown(ctx context.Context) error {
	c.mu.Lock()
	c.stopping = true
	c.inbox.Drain()
	if c.cancel != nil {
		c.cancelRequested = true
		c.cancel()
	}
	done := c.done
	c.mu.Unlock()
	c.rep.close() // wake idle SSE handlers, not only currently writing ones
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
