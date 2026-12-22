package executor

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/modelcall"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

type businessRepoFixture struct {
	*repoFixture
	t        *testing.T
	root     string
	reads    int
	acks     int
	releases int
	pending  *storage.BusinessCandidate
	failACK  bool
}

func (r *businessRepoFixture) checkClaim(c storage.ClaimedRun) bool {
	return c.Business != nil && c.Business.AllocationID == r.claim.Business.AllocationID && c.BeforeSeq == int64(r.before) && c.Binding == r.claim.Binding && c.Owner == r.claim.Owner
}

func (r *businessRepoFixture) ExecutionStatus(ctx context.Context, c storage.ClaimedRun) (string, error) {
	if !r.checkClaim(c) {
		return "", storage.ErrExecution
	}
	return r.repoFixture.ExecutionStatus(ctx, r.claim)
}

func (r *businessRepoFixture) OpenBound(ctx context.Context, c storage.ClaimedRun) (session.Store, error) {
	if !r.checkClaim(c) {
		return nil, storage.ErrExecution
	}
	return r.repoFixture.OpenBound(ctx, r.claim)
}

func (r *businessRepoFixture) Finalize(context.Context, storage.ClaimedRun, run.CompletionEvidence) (run.Snapshot, error) {
	r.t.Error("business called ordinary finalize")
	return run.Snapshot{}, storage.ErrExecution
}

func (r *businessRepoFixture) ReadClaimedEvidence(ctx context.Context, c storage.ClaimedRun) (storage.ClaimedEvidence, error) {
	r.reads++
	events, closed := r.store.prefix()
	if closed || !r.checkClaim(c) || r.acks != 0 {
		return storage.ClaimedEvidence{}, storage.ErrExecution
	}
	return storage.ClaimedEvidence{EndSeq: int64(len(events)), Events: events[c.BeforeSeq:]}, ctx.Err()
}

func (r *businessRepoFixture) FinalizeBusinessRun(ctx context.Context, c storage.ClaimedRun, e run.CompletionEvidence, end int64, candidate *storage.BusinessCandidate) (run.Snapshot, error) {
	r.acks++
	r.pending = candidate
	events, _ := r.store.prefix()
	if !r.checkClaim(c) || end != int64(len(events)) || r.releases != 0 {
		return run.Snapshot{}, storage.ErrExecution
	}
	if entries, err := os.ReadDir(r.root); err != nil || len(entries) != 0 {
		r.t.Errorf("finalized before business resources removed: %v %v", entries, err)
	}
	if r.failACK {
		return run.Snapshot{}, errors.New("synthetic unconfirmed terminal ACK")
	}
	return r.repoFixture.Finalize(ctx, r.claim, e)
}

func (r *businessRepoFixture) ReleaseBusinessAllocation(ctx context.Context, c storage.ClaimedRun) error {
	if !r.checkClaim(c) || r.acks != 1 || r.failACK {
		return storage.ErrExecution
	}
	r.releases++
	return ctx.Err()
}

func phaseOneBusinessFixture(t *testing.T, backend *backendFixture, edit func(*BusinessConfig)) (*Executor, *businessRepoFixture, *backendFixture) {
	t.Helper()
	chat := &backendFixture{}
	base, fixture, slots := executorFixture(t, chat, nil)
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	c := fixture.claim
	c.WorkDir = filepath.Join(root, c.SessionID, "work")
	c.BeforeSeq = 1
	fixture.before = 1
	fixture.store.events = nil
	if _, err := fixture.store.Append(t.Context(), 0, session.TypeSessionStart, session.SessionStart{ID: c.SessionID, WorkDir: c.WorkDir, Model: c.Model, FormatVersion: session.FormatVersion}); err != nil {
		t.Fatal(err)
	}
	accepted := time.Now()
	budget, err := run.NewBusinessBudget(accepted, time.Minute, run.BusinessAllowance{Tokens: 360000, Calls: 3}, run.BusinessAllowance{Tokens: 120000, Calls: 1}, run.BusinessAllowance{Tokens: 240000, Calls: 2})
	if err != nil {
		t.Fatal(err)
	}
	allocation, err := auth.RandomToken()
	if err != nil {
		t.Fatal(err)
	}
	c.Business = &storage.BusinessClaim{Stage: run.BusinessRoute, Budget: budget, AcceptedAt: accepted, Authorized: true, AllocationID: allocation}
	fixture.claim = c
	repo := &businessRepoFixture{repoFixture: fixture, root: root, t: t}
	registry, err := NewBusinessRegistry(nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := base.config
	cfg.Thinking = true
	cfg.Compact = session.CompactPolicy{TriggerTokens: 1, RetainTurns: 1}
	cfg.Summary = &cfg.Main
	cfg.Preview = func(auth.Principal, string, string, int64, string) { t.Error("business preview published") }
	cfg.Business = &BusinessConfig{Root: root, Main: modelcall.Spec{Backend: backend, OutputLimit: 8000, Timeout: time.Second}, Registry: registry,
		Verify: func(context.Context, storage.ClaimedRun, storage.ClaimedEvidence) (*storage.BusinessCandidate, error) {
			return nil, nil
		}}
	if edit != nil {
		edit(cfg.Business)
	}
	e, err := New(repo, func(context.Context, storage.ClaimedRun) (Environment, error) {
		t.Error("ordinary authorizer entered for business")
		return Environment{}, ErrConfig
	}, slots, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	return e, repo, chat
}

func businessFixtureMessage(content string, calls ...schema.ToolCall) modelcall.Reply {
	return modelcall.Reply{ResourcesClosed: true, UsageComplete: true, Message: &schema.Message{Role: schema.RoleAssistant, Content: content, ToolCalls: calls, Usage: &schema.Usage{PromptTokens: 3, CompletionTokens: 5}}}
}

type phaseOneTool struct {
	name string
	run  func(context.Context) (string, error)
}

func (t phaseOneTool) Name() string                      { return t.name }
func (t phaseOneTool) Definition() schema.ToolDefinition { return schema.ToolDefinition{Name: t.name} }
func (phaseOneTool) Spec() tools.ToolSpec                { return tools.ToolSpec{} }
func (phaseOneTool) Meta() schema.ToolMeta               { return schema.ToolMeta{SideEffect: schema.SideEffectRead} }
func (t phaseOneTool) Execute(ctx context.Context, _ json.RawMessage) (string, error) {
	return t.run(ctx)
}

func TestPhaseOneExecutorParentChildRealIntervals(t *testing.T) {
	const maxLifeEvents = 5 + 2 + 9 + 16
	before := int64(1)
	opened := 0
	var repo *businessRepoFixture
	const maxPrompt = storage.BusinessPromptBytes
	tool := phaseOneTool{name: "fixture_read", run: func(context.Context) (string, error) {
		// This NUL-heavy value expands 6x, and more than 8K is not a successful receipt.
		return strings.Repeat("\x00", 8192), nil
	}}
	attempt := &backendFixture{attempt: func(_ context.Context, _ []schema.Message, definitions []schema.ToolDefinition, output int) (modelcall.Reply, error) {
		if output != businessMaxOutput {
			t.Errorf("output bound = %d", output)
		}
		if repo.claim.Business.Stage == run.BusinessRoute {
			if len(definitions) != 0 {
				t.Error("route received a tool")
			}
			return businessFixtureMessage(`{"kind":"route"}` + strings.Repeat(" ", businessAnswerBytes-len(`{"kind":"route"}`))), nil
		}
		if len(definitions) != 1 || definitions[0].Name != tool.name {
			t.Errorf("wrong readonly manifest: %v", definitions)
		}
		if int64(len(repo.store.events)) == repo.before+3 { // system/start/user; no preview/compaction/thinking.
			calls := make([]schema.ToolCall, businessToolCalls)
			for i := range calls {
				calls[i] = schema.ToolCall{ID: strings.Repeat("x", 127) + string(rune('a'+i)), Name: tool.name, Arguments: json.RawMessage(strings.Repeat(" ", businessToolArgs-2) + `{}`)}
			}
			return businessFixtureMessage(strings.Repeat("\x00", businessAnswerBytes), calls...), nil
		}
		return businessFixtureMessage(`{"kind":"checked"}`), nil
	}}
	e, r, chat := phaseOneBusinessFixture(t, attempt, func(cfg *BusinessConfig) {
		reg, err := NewBusinessRegistry([]BusinessRegistration{{Capability: Capability{"fixture", 1}, ToolNames: []string{tool.name},
			Factory: func(_ context.Context, owner auth.Principal, raw json.RawMessage) (business.Business, error) {
				opened++
				if owner != repo.claim.Owner || string(raw) != `{"fixture":true}` {
					return business.Business{}, ErrConfig
				}
				return business.Business{Prompt: business.PromptLayers{Role: "readonly"}, Tools: func(string) []tools.BaseTool { return []tools.BaseTool{tool} },
					Policy: func(context.Context, policy.Call) policy.Verdict {
						return policy.Verdict{Decision: policy.Allow, Reason: strings.Repeat("x", 100000)}
					}}, nil
			}}})
		if err != nil {
			t.Fatal(err)
		}
		cfg.Registry = reg
		cfg.RoutePrompt.Role = strings.Repeat("\x00", 15000)
		cfg.Verify = func(_ context.Context, claim storage.ClaimedRun, proof storage.ClaimedEvidence) (*storage.BusinessCandidate, error) {
			if claim.BeforeSeq != before || proof.Events[0].Seq != before+1 || proof.Events[len(proof.Events)-1].Type != session.TypeSessionEnd {
				t.Fatal("wrong committed interval passed to Verify")
			}
			var end session.SessionEnd
			if err := proof.Events[len(proof.Events)-1].Decode(&end); err != nil || end.Run == nil || end.Run.ID != claim.Binding.RunID || end.Run.Verification != session.Passed {
				t.Fatalf("no real verified ending: %+v %v", end, err)
			}
			if claim.Business.Stage == run.BusinessRoute {
				return &storage.BusinessCandidate{Capability: "fixture", CapabilityVersion: 1, Kind: "routed", ChildPrompt: strings.Repeat("中", maxPrompt/3), Binding: json.RawMessage(`{"fixture":true}`)}, nil
			}
			return &storage.BusinessCandidate{Capability: "fixture", CapabilityVersion: 1, Kind: "fixture_result", Data: json.RawMessage(`{"mock":true}`)}, nil
		}
	})
	repo = r
	r.claim.Prompt = strings.Repeat("\x00", maxPrompt-1) + "x"
	out, err := e.Execute(t.Context(), r.claim)
	if err != nil || out.Snapshot.Status != run.Succeeded || r.reads != 1 || r.releases != 1 || opened != 0 || attempt.calls.Load() != 1 || r.pending == nil {
		t.Fatalf("route: %+v %v read=%d release=%d factory=%d pending=%+v", out, err, r.reads, r.releases, opened, r.pending)
	}
	prefix, _ := r.store.prefix()
	before = int64(len(prefix))
	r.acks, r.releases, r.reads = 0, 0, 0
	r.store = &storeFixture{events: prefix}
	r.before, r.claim.BeforeSeq = before, before
	r.claim.Prompt = r.pending.ChildPrompt
	r.claim.Binding.RunID = "r_fixture002"
	alloc, err := auth.RandomToken()
	if err != nil {
		t.Fatal(err)
	}
	r.claim.Business = &storage.BusinessClaim{Stage: run.BusinessReadOnly, Capability: "fixture", CapabilityVersion: 1, Authorized: true, AcceptedAt: r.claim.Business.AcceptedAt,
		Budget: r.claim.Business.Budget, AllocationID: alloc, Binding: r.pending.Binding}
	out, err = e.Execute(t.Context(), r.claim)
	if err != nil || out.Snapshot.Status != run.Succeeded || r.reads != 1 || r.releases != 1 || opened != 1 || chat.calls.Load() != 0 || attempt.calls.Load() != 3 || r.pending == nil {
		t.Fatalf("readonly: %+v %v read=%d release=%d factory=%d pending=%+v", out, err, r.reads, r.releases, opened, r.pending)
	}
	events, _ := r.store.prefix()
	var total, results int
	for _, event := range events {
		total += len(event.Data)
		if event.Type == session.TypeToolResult {
			results++
			var receipt session.ToolResult
			if event.Decode(&receipt) != nil || !receipt.IsError || receipt.ArtifactRef != "" || len(receipt.Output) > 8192 {
				t.Fatal("oversized tool result escaped the preview/error boundary")
			}
		}
	}
	if total >= 1348<<10 || len(events) > maxLifeEvents || results != businessToolCalls {
		t.Fatalf("unexpected real events: size=%d, events=%d, receipts=%d", total, len(events), results)
	}
}

func TestPhaseOneExecutorUncertainExecutionRetainsOwnership(t *testing.T) {
	for _, mode := range []string{"unexpected-file", "store-close", "terminal-ack", "bad-precheck", "oversize", "route-tool", "readonly-unauthorized", "already-expired", "already-canceled"} {
		t.Run(mode, func(t *testing.T) {
			var r *businessRepoFixture
			b := &backendFixture{attempt: func(context.Context, []schema.Message, []schema.ToolDefinition, int) (modelcall.Reply, error) {
				switch mode {
				case "unexpected-file":
					if err := os.WriteFile(filepath.Join(r.claim.WorkDir, "unknown"), []byte("fixture"), 0600); err != nil {
						t.Fatal(err)
					}
				case "oversize":
					return businessFixtureMessage(strings.Repeat("x", businessAnswerBytes+1)), nil
				case "route-tool":
					return businessFixtureMessage("", schema.ToolCall{ID: "test", Name: "read_file", Arguments: json.RawMessage(`{}`)}), nil
				}
				return businessFixtureMessage(`{"kind":"route"}`), nil
			}}
			e, repo, _ := phaseOneBusinessFixture(t, b, func(c *BusinessConfig) {
				c.Verify = func(context.Context, storage.ClaimedRun, storage.ClaimedEvidence) (*storage.BusinessCandidate, error) {
					return &storage.BusinessCandidate{Kind: "routed", ChildPrompt: "invalid"}, nil
				}
			})
			r = repo
			if mode == "store-close" {
				r.store.closeErr = errors.New("unconfirmed close")
			}
			if mode == "readonly-unauthorized" {
				r.claim.Business.Stage, r.claim.Business.Authorized = run.BusinessReadOnly, false
				r.claim.Business.Capability, r.claim.Business.CapabilityVersion, r.claim.Business.Binding = "fixture", 1, json.RawMessage(`{}`)
			}
			if mode == "already-expired" {
				r.claim.Business.AcceptedAt = time.Now().Add(-3 * time.Minute)
				r.claim.Business.Budget.Deadline = time.Now().Add(-time.Minute)
			}
			if mode == "already-canceled" {
				r.status.Store(1)
			}
			r.failACK = mode == "terminal-ack"
			out, err := e.Execute(t.Context(), r.claim)
			switch mode {
			case "unexpected-file", "store-close", "terminal-ack":
				if !errors.Is(err, ErrStopService) || !out.StopService || r.releases != 0 {
					t.Fatalf("unconfirmed execution: %+v %v release=%d", out, err, r.releases)
				}
				_, readErr := os.Stat(r.claim.WorkDir)
				if mode == "terminal-ack" && !errors.Is(readErr, os.ErrNotExist) || mode != "terminal-ack" && (readErr != nil || r.acks != 0) {
					t.Fatalf("wrong disk preservation/ordering: %v ack=%d", readErr, r.acks)
				}
			case "bad-precheck":
				if err != nil || out.Snapshot.Status != run.Succeeded || r.releases != 1 || r.pending != nil {
					t.Fatalf("precheck should not alter execution truth: %+v %v %+v", out, err, r.pending)
				}
			default:
				if err == nil || out.StopService || r.releases != 1 || r.pending != nil || r.reads != 0 || out.Snapshot.Status == run.Succeeded {
					t.Fatalf("denied execution: %+v %v reads=%d pending=%+v", out, err, r.reads, r.pending)
				}
				if mode == "readonly-unauthorized" || mode == "already-expired" || mode == "already-canceled" {
					events, _ := r.store.prefix()
					if b.calls.Load() != 0 || r.opens.Load() != 0 || int64(len(events)) != r.claim.BeforeSeq {
						t.Fatal("pre-execution rejection opened Store/model or invented events")
					}
				}
				if mode == "already-expired" && out.Evidence.BudgetReason != "duration_budget" || mode == "already-canceled" && out.Snapshot.Status != run.Canceled {
					t.Fatalf("early expiration/cancellation misclassified: %+v", out)
				}
			}
		})
	}
}

func TestPhaseOneRootPreservesLeftovers(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	leftover := filepath.Join(root, "old")
	if err := os.Mkdir(leftover, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := inspectBusinessRoot(root); !errors.Is(err, ErrArtifactsUnconfirmed) {
		t.Fatalf("unconfirmed leftover did not fail startup: %v", err)
	}
	if _, err := os.Stat(leftover); err != nil {
		t.Fatal("startup changed unknown directory", err)
	}
}

type phaseOneExpiryQueue struct {
	*queueFixture
	expire func(context.Context) error
}

func (q phaseOneExpiryQueue) ExpireBusinessQueue(ctx context.Context) error { return q.expire(ctx) }

func TestPhaseOneWorkerExpiresQueueWithFullCapacity(t *testing.T) {
	entered, expired, joined := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	e, r, _ := executorFixture(t, &backendFixture{attempt: func(ctx context.Context, _ []schema.Message, _ []schema.ToolDefinition, _ int) (modelcall.Reply, error) {
		close(entered)
		<-ctx.Done()
		close(joined)
		return modelcall.Reply{ResourcesClosed: true}, ctx.Err()
	}}, nil)
	q := phaseOneExpiryQueue{queueFixture: &queueFixture{claims: []storage.ClaimedRun{r.claim}}, expire: func(ctx context.Context) error {
		select {
		case <-entered:
			once.Do(func() { close(expired) })
		default:
		}
		return ctx.Err()
	}}
	c := workerConfigFixture()
	c.PollInterval = 10 * time.Millisecond
	w, err := NewWorker(t.Context(), e, q, c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	waitFixture(t, expired)
	if q.calls.Load() != 1 {
		t.Fatalf("expiry incorrectly consumed a claim or execution slot: %d", q.calls.Load())
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	waitFixture(t, joined)
}
