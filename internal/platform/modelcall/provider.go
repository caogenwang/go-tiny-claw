// Package modelcall controls bounded Web model attempts without changing the
// kernel provider interface or building a second model history.
package modelcall

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	"github.com/caogenwang/go-tiny-claw/internal/provider"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

var (
	ErrConfig               = errors.New("invalid bounded model controller configuration")
	ErrClosed               = errors.New("bounded model controller closed")
	ErrReply                = errors.New("bounded model backend returned no assistant reply")
	ErrCallTimeout          = errors.New("bounded model attempt deadline exceeded")
	ErrResourcesUnconfirmed = errors.New("model resource closure unconfirmed")
)

// Backend is a TRUSTED adapter, not an arbitrary LLMProvider. InputUpperBound
// must cover the complete protocol request, including tools and model overhead;
// character estimates are not sufficient. Both methods must honor ctx and must
// return only after their local execution stops. GenerateBounded must actually
// enforce outputLimit upstream and perform exactly one attempt (no hidden retry).
// A network token-count request is itself a model call and cannot be hidden in
// InputUpperBound; this preflight must be local or use an already trusted bound.
// Neither a local response truncation nor this interface alone proves a bound.
type Backend interface {
	InputUpperBound(context.Context, []schema.Message, []schema.ToolDefinition) (int, error)
	GenerateBounded(context.Context, []schema.Message, []schema.ToolDefinition, int) (Reply, error)
}

// Reply transfers ownership of Message to the caller. UsageComplete is evidence
// from the adapter, not inferred from nonzero counters. ResourcesClosed must be
// true even on an error when all request bodies/streams have been closed. False
// means the slot cannot be released and the service must stop admitting calls.
type Reply struct {
	Message         *schema.Message
	UsageComplete   bool
	ResourcesClosed bool
}

// Spec is trusted deployment configuration, never an HTTP request field.
type Spec struct {
	Backend     Backend
	OutputLimit int
	Timeout     time.Duration
}

func (s Spec) valid() bool {
	return s.Backend != nil && s.OutputLimit > 0 && s.Timeout > 0 && s.Timeout <= time.Minute
}

// Group belongs to one run. Main and summary share the same budget, slots and
// failure context. Pass Context() to harness.Run as well, so fatal summary
// control errors cannot be swallowed by the kernel's best-effort compaction.
// Group does not own the global slots, budget persistence, session or permit.
type Group struct {
	ctx           context.Context
	cancel        context.CancelCauseFunc
	budget        *run.CallBudget
	slots         *scheduler.CallSlots
	tenant        string
	main, summary *boundedProvider

	mu                   sync.Mutex
	calls                sync.WaitGroup // Add is guarded against Close by mu.
	closed               bool
	fatal                error
	resourcesUnconfirmed bool
}

func New(ctx context.Context, budget *run.CallBudget, slots *scheduler.CallSlots, tenant string, main Spec, summary *Spec) (*Group, error) {
	if ctx == nil || budget == nil || slots == nil || !scheduler.ValidIdentifier(tenant) || !main.valid() || (summary != nil && !summary.valid()) {
		return nil, ErrConfig
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithCancelCause(ctx)
	g := &Group{ctx: callCtx, cancel: cancel, budget: budget, slots: slots, tenant: tenant}
	g.main = &boundedProvider{group: g, spec: main}
	if summary != nil {
		g.summary = &boundedProvider{group: g, spec: *summary}
	}
	return g, nil
}

func (g *Group) Context() context.Context { return g.ctx }
func (g *Group) Main() provider.LLMProvider {
	if backend, ok := g.main.spec.Backend.(streamBackend); ok {
		return &streamProvider{g.main, backend}
	}
	return g.main
}
func (g *Group) Summary() provider.LLMProvider {
	if g.summary == nil {
		return nil
	}
	return g.summary
}

// Err is internal execution evidence, not a public error DTO. Close reports
// closure uncertainty separately; an exhausted budget is not a close failure.
func (g *Group) Err() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.fatal
}

func (g *Group) begin() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return ErrClosed
	}
	if g.fatal != nil {
		return g.fatal
	}
	if err := context.Cause(g.ctx); err != nil {
		return err
	}
	g.calls.Add(1)
	return nil
}

func (g *Group) fail(err error, resourcesUnconfirmed bool) {
	g.mu.Lock()
	if g.fatal == nil {
		g.fatal = err
	}
	g.resourcesUnconfirmed = g.resourcesUnconfirmed || resourcesUnconfirmed
	g.mu.Unlock()
	g.cancel(err)
	if resourcesUnconfirmed {
		// Close only admission. Existing calls still own their leases and must
		// be canceled/joined by the service executor, not released here.
		g.slots.Close()
	}
}

// Close rejects new calls, cancels and JOINS actual callers. It intentionally
// cannot time out and detach a misbehaving backend. The service must retain its
// permit/execution ownership until actual execution and resource cleanup stop.
// On unconfirmed resource closure the lease remains charged to global capacity;
// Close returns an error, never pretending the uncertain stream was reclaimed.
func (g *Group) Close() error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
	g.cancel(ErrClosed)
	g.calls.Wait()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.resourcesUnconfirmed {
		return ErrResourcesUnconfirmed
	}
	return nil
}

// Only a bounded streaming backend can opt in. Summary calls stay synchronous.
type streamBackend interface {
	GenerateStreamBounded(context.Context, []schema.Message, []schema.ToolDefinition, int, func(string)) (Reply, error)
}
type streamProvider struct {
	*boundedProvider
	backend streamBackend
}

func (p *streamProvider) GenerateStream(ctx context.Context, msgs []schema.Message, tools []schema.ToolDefinition, onChunk func(string)) (*schema.Message, error) {
	return p.generate(ctx, msgs, tools, func(c context.Context, limit int) (Reply, error) {
		return p.backend.GenerateStreamBounded(c, msgs, tools, limit, onChunk)
	})
}

type boundedProvider struct {
	group *Group
	spec  Spec
}

var _ provider.LLMProvider = (*boundedProvider)(nil)

func (p *boundedProvider) MetricIdentity() (string, string) {
	if b, ok := p.spec.Backend.(*OpenAIBackend); ok {
		return "openai-compatible", b.model
	}
	return "bounded", ""
}

func (p *boundedProvider) Generate(ctx context.Context, msgs []schema.Message, tools []schema.ToolDefinition) (*schema.Message, error) {
	return p.generate(ctx, msgs, tools, func(c context.Context, limit int) (Reply, error) {
		return p.spec.Backend.GenerateBounded(c, msgs, tools, limit)
	})
}
func (p *boundedProvider) generate(ctx context.Context, msgs []schema.Message, tools []schema.ToolDefinition, attempt func(context.Context, int) (Reply, error)) (*schema.Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g := p.group
	if err := g.begin(); err != nil {
		return nil, err
	}
	defer g.calls.Done()
	linked, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(g.ctx, cancel)
	defer stop()
	defer cancel()
	if g.ctx.Err() != nil {
		cancel()
	}

	lease, err := g.slots.Acquire(linked, g.tenant)
	if err != nil {
		g.fail(err, false)
		return nil, err
	}
	release := true // No backend attempt has started yet.
	defer func() {
		if release {
			lease.Close()
		}
	}()
	callCtx, cancelCall := context.WithTimeout(linked, p.spec.Timeout)
	defer cancelCall()

	input, err := p.spec.Backend.InputUpperBound(callCtx, msgs, tools)
	if deadlineErr := callCtx.Err(); deadlineErr != nil {
		if errors.Is(deadlineErr, context.DeadlineExceeded) {
			deadlineErr = errors.Join(ErrCallTimeout, deadlineErr)
		}
		g.fail(deadlineErr, false)
		return nil, deadlineErr
	}
	if err != nil {
		err = errors.Join(run.ErrCallBound, err)
		g.fail(err, false)
		return nil, err
	}
	reservation, err := g.budget.Reserve(input, p.spec.OutputLimit)
	if err != nil {
		if errors.Is(err, run.ErrCallBudget) {
			err = errors.Join(err, schema.ErrCallBudget)
		}
		g.fail(err, false)
		return nil, err
	}
	// Cancellation after preflight must not initiate an upstream request. Keep
	// this reservation conservatively charged rather than inventing a refund.
	if err := callCtx.Err(); err != nil {
		reservation.Settle(nil, err)
		g.fail(err, false)
		return nil, err
	}

	reply, callErr := attempt(callCtx, p.spec.OutputLimit)
	if err := callCtx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			err = errors.Join(ErrCallTimeout, err)
		}
		callErr = errors.Join(callErr, err)
		g.fail(err, false)
	}
	// A backend may shorten our deadline or hit its own output/boundary gate.
	// These are hard run controls, not best-effort summary failures. Ordinary
	// network/provider failures still retain the reservation without this latch.
	if errors.Is(callErr, context.DeadlineExceeded) {
		callErr = errors.Join(ErrCallTimeout, callErr)
	}
	// Some transports report a bounded network timeout without the standard
	// context sentinel. Preserve its marker and add the kernel-neutral kind.
	if errors.Is(callErr, ErrCallTimeout) {
		callErr = errkind.Wrap(errkind.Timeout, callErr)
	}
	if errors.Is(callErr, ErrOutputLimit) {
		callErr = errors.Join(callErr, schema.ErrOutputLimit)
	}
	if errors.Is(callErr, run.ErrCallBudget) {
		callErr = errors.Join(callErr, schema.ErrCallBudget)
	}
	if errors.Is(callErr, ErrOutputLimit) || errors.Is(callErr, ErrCallTimeout) ||
		errors.Is(callErr, ErrModelProtocol) || errors.Is(callErr, ErrModelResponseSize) ||
		errors.Is(callErr, run.ErrCallBound) || errors.Is(callErr, run.ErrCallBudget) || errors.Is(callErr, run.ErrCallUsage) {
		g.fail(callErr, false)
	}
	if !reply.ResourcesClosed || errors.Is(callErr, ErrResourcesUnconfirmed) {
		release = false
		callErr = errors.Join(callErr, ErrResourcesUnconfirmed)
		g.fail(ErrResourcesUnconfirmed, true)
	}
	if callErr == nil && (reply.Message == nil || reply.Message.Role != schema.RoleAssistant) {
		callErr = ErrReply
		g.fail(callErr, false)
	}
	var usage *schema.Usage
	if reply.Message != nil {
		usage = reply.Message.Usage
	}
	settleErr := callErr
	if !reply.UsageComplete {
		settleErr = errors.Join(settleErr, errors.New("incomplete model usage"))
	}
	if err := reservation.Settle(usage, settleErr); err != nil {
		callErr = errors.Join(callErr, err)
		g.fail(err, false)
	}
	if callErr != nil {
		return nil, callErr
	}

	// Do not advertise partial counters as complete recorded usage or mutate a
	// backend-owned Usage pointer. Successful explicit zero remains meaningful.
	msg := *reply.Message
	msg.Usage = nil
	if reply.UsageComplete && usage != nil {
		value := *usage
		msg.Usage = &value
	}
	return &msg, nil
}
