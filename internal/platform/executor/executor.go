// Package executor joins durably claimed Web runs to the unchanged harness.
// Worker optionally coordinates bounded queue claims. Neither owns the DB permit
// or implements HTTP handlers; the service owner must retain its DB and permit.
package executor

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/engine"
	"github.com/caogenwang/go-tiny-claw/internal/harness"
	"github.com/caogenwang/go-tiny-claw/internal/observability"
	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/modelcall"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

var (
	ErrConfig       = errors.New("invalid claimed-run executor configuration")
	ErrStopped      = errors.New("claimed-run executor stopped")
	ErrBusy         = errors.New("claimed-run executor capacity or session already occupied")
	ErrStopService  = errors.New("execution authority or resource confirmation lost; stop service")
	errUserCanceled = errors.New("observed persistent user cancellation")
	errRunDeadline  = errors.New("run duration budget reached")
)

// Repository is a trusted bound persistence adapter. Every method is local or
// honors ctx with finite operations. OpenBound transfers Store ownership even on
// error; no retry, fallback history, or hidden model execution is permitted.
type Repository interface {
	ExecutionStatus(context.Context, storage.ClaimedRun) (string, error)
	OpenBound(context.Context, storage.ClaimedRun) (session.Store, error)
	Finalize(context.Context, storage.ClaimedRun, run.CompletionEvidence) (run.Snapshot, error)
}

// Authorize must revalidate CURRENT corpus permission, private workspace/journal
// ownership and fixed model before returning. Business may contain only the
// existing platform-confined Web read_file implementation (or no tools). Name
// and metadata checks cannot prove an arbitrary tool implementation safe.
// Artifacts transfers a prepared private run resource, including on error/late
// replies. TraceDir is only the prepared-directory compatibility path: it has no
// allocator byte guarantees. They are mutually exclusive deployment resources,
// NEVER HTTP fields. Hooks must honor ctx and join actual operations.
type Environment struct {
	Business  business.Business
	TraceDir  string
	Artifacts *Artifacts
}
type Authorize func(context.Context, storage.ClaimedRun) (Environment, error)

type Config struct {
	// Preview receives action text only. Empty text releases the run's buffer.
	Preview                                                               func(owner auth.Principal, sid, rid string, after int64, text string)
	MaxExecutors, TokenAllowance, SessionTokenCeiling, MaxCalls, MaxTurns int
	MaxDuration, PollInterval, OperationTimeout                           time.Duration
	Main                                                                  modelcall.Spec
	Summary                                                               *modelcall.Spec
	Thinking                                                              bool
	Compact                                                               session.CompactPolicy
	Business                                                              *BusinessConfig
}

type Outcome struct {
	Snapshot    run.Snapshot
	Evidence    run.CompletionEvidence
	StopService bool // No terminal ACK exists when Finalize was skipped/failed.
}

type Executor struct {
	repo         Repository
	businessRoot *os.Root // Startup identity pinned until actual shutdown joins.
	authorize    Authorize
	config       Config
	slots        *scheduler.CallSlots
	mu           sync.Mutex
	active       map[string]context.CancelCauseFunc // session -> bounded live executor
	worker       *Worker                            // Exclusive coordinator; no direct Execute after binding.
	calls        sync.WaitGroup
	stopped      bool
	stopErr      error
	closeRoot    sync.Once
	done         chan struct{}
}

func validModelSpec(s modelcall.Spec) bool {
	return s.Backend != nil && s.OutputLimit > 0 && s.Timeout > 0 && s.Timeout <= time.Minute
}

func New(repo Repository, authorize Authorize, slots *scheduler.CallSlots, c Config) (*Executor, error) {
	if repo == nil || authorize == nil || slots == nil || c.MaxExecutors < 1 || c.MaxExecutors > 10000 || c.TokenAllowance < 1 || c.SessionTokenCeiling < 0 || c.MaxCalls < 1 || c.MaxCalls > 10000 || c.MaxTurns < 1 || c.MaxTurns > 10000 || c.MaxDuration <= 0 || c.MaxDuration > 10*time.Minute || c.PollInterval < 10*time.Millisecond || c.PollInterval > time.Second || c.OperationTimeout <= 0 || c.OperationTimeout > 5*time.Second || !validModelSpec(c.Main) || (c.Summary != nil && !validModelSpec(*c.Summary)) {
		return nil, ErrConfig
	}
	if c.Summary != nil {
		copy := *c.Summary
		c.Summary = &copy
	}
	var root *os.Root
	if c.Business != nil {
		var err error
		c.Business, root, err = configureBusiness(repo, c.Business)
		if err != nil {
			return nil, err
		}
	}
	return &Executor{repo: repo, businessRoot: root, authorize: authorize, slots: slots, config: c, active: make(map[string]context.CancelCauseFunc), done: make(chan struct{})}, nil
}

func (e *Executor) stop(err error) {
	e.mu.Lock()
	if !e.stopped {
		e.stopped = true
		close(e.done)
	}
	if err != ErrStopped && e.stopErr == nil {
		e.stopErr = err
	}
	for _, cancel := range e.active {
		cancel(ErrStopped)
	}
	e.mu.Unlock()
	e.slots.Close() // No new model admission; active leases still belong to calls.
}
func (e *Executor) isStopped() bool { e.mu.Lock(); defer e.mu.Unlock(); return e.stopped }

// Done lets the lifecycle owner stop HTTP/queue admission immediately, even
// while Close is still joining an uncooperative call. Done is NOT a stop ACK.
func (e *Executor) Done() <-chan struct{} { return e.done }

// Close stops admission, cancels ALL local runs and JOINS actual harness/model/
// Store cleanup. It does not detach, release uncertain model leases, close the
// shared DB, delete workspaces, or close the caller's permit. That permit must
// remain held until this join and the service's other lifecycle owners finish.
func (e *Executor) Close() error {
	e.mu.Lock()
	worker := e.worker
	// Seal unmanaged admission under the same lock as Worker construction, so
	// Close cannot miss a coordinator attached between this check and stop.
	if worker == nil && !e.stopped {
		e.stopped = true
		close(e.done)
	}
	e.mu.Unlock()
	if worker != nil {
		return worker.Close()
	}
	return e.close()
}

// close joins just execution. Worker.Close also joins in-flight queue claims.
func (e *Executor) close() error {
	e.stop(ErrStopped)
	e.calls.Wait()
	e.closeRoot.Do(func() {
		if e.businessRoot != nil {
			if err := e.businessRoot.Close(); err != nil {
				e.stop(errors.Join(ErrArtifactsUnconfirmed, err))
			}
		}
	})
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopErr != nil {
		return errors.Join(ErrStopService, e.stopErr)
	}
	return nil
}

func (e *Executor) Execute(ctx context.Context, claim storage.ClaimedRun) (Outcome, error) {
	return e.execute(ctx, claim, nil)
}

func (e *Executor) execute(ctx context.Context, claim storage.ClaimedRun, owner *Worker) (out Outcome, executionErr error) {
	if ctx == nil || !claim.Owner.Valid() || !workspace.ValidSessionID(claim.SessionID) || !workspace.ValidRunID(claim.Binding.RunID) || claim.Binding.DeploymentID == "" || claim.Binding.InstanceID == "" || claim.Binding.Generation == "" || !filepath.IsAbs(claim.WorkDir) || claim.Model == "" || claim.Prompt == "" {
		return out, ErrConfig
	}
	e.mu.Lock()
	if e.stopped {
		e.mu.Unlock()
		return out, ErrStopped
	}
	if e.worker != owner || len(e.active) >= e.config.MaxExecutors || e.active[claim.SessionID] != nil {
		e.mu.Unlock()
		return out, ErrBusy
	}
	root, cancelRoot := context.WithCancelCause(ctx)
	e.active[claim.SessionID] = cancelRoot
	e.calls.Add(1)
	e.mu.Unlock()
	var releaseTransition func()
	defer func() {
		cancelRoot(ErrStopped)
		e.mu.Lock()
		delete(e.active, claim.SessionID)
		e.mu.Unlock()
		if releaseTransition != nil {
			releaseTransition()
		}
		e.calls.Done()
	}()
	var businessRepo BusinessRepository
	var allowance run.BusinessAllowance
	var endSeq int64
	if claim.Business != nil {
		var err error
		allowance, err = e.businessClaim(claim)
		if err != nil {
			e.stop(err)
			out.StopService = true
			return out, errors.Join(ErrStopService, err)
		}
		claim = copyBusinessClaim(claim)
		businessRepo = e.repo.(BusinessRepository) // Required at startup for Config.Business.
		endSeq = claim.BeforeSeq                   // Early cancel/expiry can have no new events.
	}
	runCtx, cancelRun := e.executionContext(root, claim)
	defer cancelRun()

	var businessDirs *businessWorkspace
	var candidate *storage.BusinessCandidate
	var owned *trackedStore
	var sess *session.Session
	var group *modelcall.Group
	var artifacts *Artifacts
	var userCanceled atomic.Bool
	var stopWatch context.CancelFunc
	var watchDone chan struct{}
	var limit, total int
	// This path runs even if harness returns nil after closing its Session on a
	// usage/open failure: we retain the original owned handle and its Close result.
	defer func() {
		// Capture execution causes before cleanup: a late deadline/cancel during
		// Close cannot rewrite an already completed model/error outcome.
		cause := context.Cause(runCtx)
		canceled := userCanceled.Load() && errors.Is(context.Cause(root), errUserCanceled)
		var controlErr, closeErr error
		if group != nil {
			controlErr = group.Err()
			closeErr = group.Close()
		}
		if sess != nil {
			usage, err := sess.Usage()
			if err == nil {
				total, err = checkedUsageTotal(usage)
			}
			if err != nil {
				executionErr = errors.Join(executionErr, err)
				e.stop(err)
			}
			closeErr = errors.Join(closeErr, sess.Close())
		} else if owned != nil {
			closeErr = errors.Join(closeErr, owned.Close())
		}
		// Actual model/Store close precedes sealing, and the authority probe stays
		// alive while artifact I/O joins. An uncertain close/fault cannot seal.
		if artifacts != nil {
			closed := closeErr == nil && (owned == nil || owned.Fault() == nil)
			closeErr = errors.Join(closeErr, artifacts.finish(closed))
		}
		if businessDirs != nil {
			// Retain directories on any unconfirmed Stop/Close; no generic
			// cleanup or release can substitute for the bound resource checks.
			if closeErr == nil && (owned == nil || owned.Fault() == nil) && !e.isStopped() {
				closeErr = businessDirs.remove()
			}
			closeErr = errors.Join(closeErr, businessDirs.close())
			if closeErr != nil {
				closeErr = errors.Join(ErrArtifactsUnconfirmed, closeErr)
			}
		}
		if stopWatch != nil {
			stopWatch()
			<-watchDone
		}
		if closeErr != nil {
			e.stop(closeErr)
		}
		if owned != nil && owned.Fault() != nil {
			e.stop(owned.Fault())
		}
		confirmed := closeErr == nil && (owned == nil || owned.Fault() == nil)
		out.Evidence = completionEvidence(executionErr, controlErr, cause, canceled, confirmed, total, limit)
		executionErr = errors.Join(executionErr, closeErr)
		if e.isStopped() {
			out.StopService = true
			executionErr = errors.Join(executionErr, ErrStopService)
			return // Preserve active DB ownership for verified startup recovery.
		}
		if owner != nil {
			// Keep claims excluded from terminal commit until local active
			// admission is removed, including an ACK failure after commit.
			// Models/Store and filesystem handles are already closed.
			owner.transition.Lock()
			releaseTransition = owner.transition.Unlock
			if e.isStopped() {
				out.StopService = true
				executionErr = errors.Join(executionErr, ErrStopService)
				return
			}
		}
		finalCtx, cancel := context.WithTimeout(context.Background(), e.config.OperationTimeout)
		var err error
		if businessRepo == nil {
			out.Snapshot, err = e.repo.Finalize(finalCtx, claim, out.Evidence)
		} else {
			out.Snapshot, err = businessRepo.FinalizeBusinessRun(finalCtx, claim, out.Evidence, endSeq, candidate)
			if err == nil {
				err = finalCtx.Err() // No release on a late or ambiguous terminal ACK.
			}
		}
		cancel()
		if err == nil && businessRepo != nil {
			if !confirmedTerminal(out.Snapshot, claim) {
				err = ErrWorkerOutcome
			} else {
				releaseCtx, cancel := context.WithTimeout(context.Background(), e.config.OperationTimeout)
				err = businessRepo.ReleaseBusinessAllocation(releaseCtx, claim)
				if err == nil {
					err = releaseCtx.Err()
				}
				cancel()
			}
		}
		if err != nil {
			e.stop(err)
			out.StopService = true
			executionErr = errors.Join(executionErr, ErrStopService, err)
		}
	}()

	probeCtx, cancelProbe := context.WithTimeout(context.Background(), e.config.OperationTimeout)
	status, err := e.repo.ExecutionStatus(probeCtx, claim)
	cancelProbe()
	if err != nil {
		e.stop(err)
		return out, err
	}
	if status != run.Running && status != run.CancelRequested {
		e.stop(storage.ErrExecution)
		return out, storage.ErrExecution
	}
	if businessRepo != nil {
		businessDirs, err = openBusinessWorkspace(e.config.Business.Root, e.businessRoot, claim.SessionID, claim.Business.AllocationID)
		if err != nil {
			err = errors.Join(ErrArtifactsUnconfirmed, err)
			e.stop(err)
			return out, err
		}
	}
	if status == run.CancelRequested {
		userCanceled.Store(true)
		cancelRoot(errUserCanceled)
		return out, errUserCanceled
	}
	if runCtx.Err() != nil {
		return out, runCtx.Err()
	}

	watchCtx, cancelWatch := context.WithCancel(context.Background())
	stopWatch, watchDone = cancelWatch, make(chan struct{})
	go func() {
		defer close(watchDone)
		ticker := time.NewTicker(e.config.PollInterval)
		defer ticker.Stop()
		for {
			probe, cancel := context.WithTimeout(watchCtx, e.config.OperationTimeout)
			status, err := e.repo.ExecutionStatus(probe, claim)
			cancel()
			if watchCtx.Err() != nil {
				return
			}
			if err != nil {
				e.stop(err)
				return
			}
			if status == run.CancelRequested {
				userCanceled.Store(true)
				cancelRoot(errUserCanceled)
			} else if status != run.Running {
				e.stop(storage.ErrExecution)
				return
			}
			// Even after user cancellation, keep checking authority until cleanup
			// finishes: cancellation is not proof that the old executor stopped.
			select {
			case <-watchCtx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	authCtx, cancelAuth := context.WithTimeout(runCtx, e.config.OperationTimeout)
	var env Environment
	if businessRepo != nil {
		env.Business, err = e.prepareBusiness(authCtx, claim, businessDirs)
	} else {
		env, err = e.authorize(authCtx, claim)
		// Capture returned ownership even if the authorizer returned an error
		// or a late success. Never seal a foreign/reused capability.
		if env.Artifacts != nil {
			if bindErr := env.Artifacts.bind(claim, e.config.OperationTimeout, e.stop); bindErr != nil {
				e.stop(bindErr)
				err = errors.Join(err, bindErr)
			} else {
				artifacts = env.Artifacts
			}
		}
	}
	if err == nil {
		err = authCtx.Err()
	}
	cancelAuth()
	if err != nil {
		if errors.Is(err, ErrAuthorizationUnconfirmed) || errors.Is(err, ErrArtifactsUnconfirmed) {
			e.stop(err) // No task-level terminal ACK can repair lost platform authority.
		}
		return out, err
	}
	if businessRepo == nil {
		if err := validateEnvironment(&env, claim.WorkDir); err != nil {
			e.stop(err)
			return out, err
		}
	}
	openCtx, cancelOpen := context.WithTimeout(runCtx, e.config.OperationTimeout)
	store, err := e.repo.OpenBound(openCtx, claim)
	if err == nil {
		err = openCtx.Err()
	}
	cancelOpen()
	if store != nil {
		owned = newTrackedStore(store, e.config.OperationTimeout, e.stop)
	}
	if err != nil {
		e.stop(err)
		return out, err
	}
	if owned == nil {
		e.stop(ErrConfig)
		return out, ErrConfig
	}
	sess, err = session.OpenWithStore(runCtx, owned)
	if err != nil {
		if runCtx.Err() == nil {
			e.stop(err)
		}
		return out, err
	}
	if sess.ID != claim.SessionID || sess.WorkDir != claim.WorkDir || sess.Model != claim.Model {
		e.stop(storage.ErrExecution)
		return out, storage.ErrExecution
	}
	if businessRepo != nil && sess.Sequence() != claim.BeforeSeq {
		e.stop(storage.ErrExecution)
		return out, storage.ErrExecution
	}
	usage, err := sess.Usage()
	if err != nil {
		e.stop(err)
		return out, err
	}
	total, err = checkedUsageTotal(usage)
	if err != nil {
		e.stop(err)
		return out, err
	}
	tokens, calls, ceiling := e.config.TokenAllowance, e.config.MaxCalls, e.config.SessionTokenCeiling
	main, summary := e.config.Main, e.config.Summary
	if businessRepo != nil {
		tokens, calls, ceiling = allowance.Tokens, allowance.Calls, claim.Business.Budget.Root.Tokens
		main, summary = e.config.Business.spec(claim.Business.Stage), nil
	}
	limit, err = run.CumulativeLimit(total, tokens, ceiling)
	if err != nil {
		return out, err
	} // No ending invented for pre-execution rejection.
	budget, err := run.NewCallBudget(limit-total, calls)
	if err != nil {
		return out, err
	}
	group, err = modelcall.New(runCtx, budget, e.slots, claim.Owner.TenantID, main, summary)
	if err != nil {
		return out, err
	}
	opts := harness.Options{RunID: claim.Binding.RunID,
		WorkDir: claim.WorkDir, SessionID: claim.SessionID, Model: claim.Model, Prompt: claim.Prompt,
		Provider: group.Main(), SummaryProvider: group.Summary(), Thinking: e.config.Thinking,
		MaxTurns: e.config.MaxTurns, MaxTokens: limit, MaxDuration: e.config.MaxDuration, Compact: e.config.Compact,
		TraceDir: env.TraceDir, OpenSession: func(context.Context) (*session.Session, bool, error) { return sess, true, nil },
	}
	if businessRepo != nil {
		opts, err = BusinessHarnessOptions(opts)
		if err != nil {
			return out, err
		}
		// Use the shared run context as the single wall-clock authority. A
		// second timer could otherwise outlive or rebase the durable deadline.
		opts.MaxTurns, opts.MaxDuration = calls, 0
	}
	if artifacts != nil {
		before, readErr := owned.Head(runCtx)
		if readErr != nil {
			return out, readErr
		}
		opts.SpillOutput = artifacts.spill
		opts.TraceOutput = func(cleanup context.Context, _ *observability.Span) error {
			return artifacts.trace(cleanup, sess, before)
		}
	}
	if publish := e.config.Preview; businessRepo == nil && publish != nil {
		defer publish(claim.Owner, claim.SessionID, claim.Binding.RunID, 0, "")
		opts.Reporter = replyReporter(func(ctx context.Context, text string) {
			if ctx.Err() == nil && text != "" {
				publish(claim.Owner, claim.SessionID, claim.Binding.RunID, sess.Sequence(), text)
			}
		})
	}
	result, err := harness.Run(group.Context(), env.Business, opts)
	if businessRepo != nil {
		endSeq = sess.Sequence()
	}
	if err == nil && (result == nil || result.Session != sess) {
		return out, ErrConfig
	}
	if businessRepo != nil && err == nil {
		if result.Run == nil || result.Run.ID != claim.Binding.RunID || result.Run.Verification != session.Passed {
			err = storage.ErrExecution
			e.stop(err)
			return out, err
		}
		candidate, err = e.verifyBusiness(runCtx, businessRepo, claim, endSeq)
		if err != nil {
			e.stop(err)
		}
	}
	return out, err
}

// Only action chunks are transient. All other messages use committed replay.
type replyReporter func(context.Context, string)

func (r replyReporter) OnChunk(ctx context.Context, text string)         { r(ctx, text) }
func (replyReporter) OnThinking(context.Context)                         {}
func (replyReporter) OnMessage(context.Context, string)                  {}
func (replyReporter) OnToolCall(context.Context, string, string)         {}
func (replyReporter) OnToolResult(context.Context, string, string, bool) {}

func completionEvidence(runErr, controlErr, cause error, userCanceled, closed bool, total, limit int) run.CompletionEvidence {
	e := run.CompletionEvidence{ExecutorStopped: true, CloseConfirmed: closed, ExecutionFailed: runErr != nil || controlErr != nil, MaxTurnsReached: errors.Is(runErr, engine.ErrMaxTurnsExceeded)}
	failure := errors.Join(runErr, controlErr)
	switch {
	case errors.Is(failure, modelcall.ErrOutputLimit):
		e.BudgetReason = "token_budget"
	case errors.Is(failure, run.ErrCallBudget):
		e.BudgetReason = "budget" // Includes finite call-count exhaustion.
	case runErr != nil && errors.Is(cause, errRunDeadline):
		e.BudgetReason = "duration_budget"
	case errors.Is(runErr, engine.ErrBudgetExceeded):
		if limit > 0 && total >= limit {
			e.BudgetReason = "token_budget"
		} else {
			e.BudgetReason = "budget"
		}
	}
	if e.BudgetReason != "" {
		e.ExecutionFailed = true
	}
	hardFailure := errors.Is(failure, modelcall.ErrModelProtocol) || errors.Is(failure, modelcall.ErrModelResponseSize) || errors.Is(failure, modelcall.ErrResourcesUnconfirmed) || errors.Is(failure, modelcall.ErrReply) || errors.Is(failure, run.ErrCallBound) || errors.Is(failure, run.ErrCallUsage)
	cancellationFailure := runErr == nil || errors.Is(runErr, context.Canceled) || errors.Is(runErr, errUserCanceled)
	e.UserCanceled = userCanceled && e.BudgetReason == "" && cancellationFailure && !hardFailure
	return e
}

func validateEnvironment(env *Environment, workDir string) error {
	traceDir := env.TraceDir
	if env.Artifacts != nil {
		if traceDir != "" {
			return ErrConfig
		}
		traceDir = env.Artifacts.allocation.Directory
	}
	if env.Business.EnableSubagent || !filepath.IsAbs(traceDir) {
		return ErrConfig
	}
	work, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		return ErrConfig
	}
	trace, err := filepath.EvalSymlinks(traceDir)
	if err != nil {
		return ErrConfig
	}
	workInfo, err := os.Stat(work)
	if err != nil || !workInfo.IsDir() || workInfo.Mode().Perm()&0077 != 0 {
		return ErrConfig
	}
	traceInfo, err := os.Stat(trace)
	if err != nil || !traceInfo.IsDir() || traceInfo.Mode().Perm()&0077 != 0 {
		return ErrConfig
	}
	// Inode ancestry catches aliases on case-insensitive filesystems as well.
	for _, pair := range [][2]string{{work, trace}, {trace, work}} {
		other, err := os.Stat(pair[1])
		if err != nil {
			return ErrConfig
		}
		for dir := pair[0]; ; dir = filepath.Dir(dir) {
			info, err := os.Stat(dir)
			if err != nil || os.SameFile(info, other) {
				return ErrConfig
			}
			if filepath.Dir(dir) == dir {
				break
			}
		}
	}
	var approved []tools.BaseTool
	if env.Business.Tools != nil {
		approved = append([]tools.BaseTool(nil), env.Business.Tools(workDir)...)
	}
	if env.Artifacts == nil {
		env.TraceDir = trace
	}
	if len(approved) > 1 {
		return ErrConfig
	}
	for _, tool := range approved {
		if tool == nil || tool.Name() != "read_file" || tool.Spec().SideEffect || tool.Meta().SideEffect != schema.SideEffectRead || tool.Definition().Name != "read_file" {
			return ErrConfig
		}
	}
	env.Business.Tools = func(string) []tools.BaseTool { return approved }
	env.Business.Policy = func(ctx context.Context, call policy.Call) policy.Verdict {
		deny := policy.Verdict{Decision: policy.Deny, Reason: "Web only allows confined read_file"}
		if ctx.Err() != nil || !call.Known || call.SideEffect || call.Tool != "read_file" {
			return deny
		}
		var args struct {
			Path string `json:"path"`
		}
		if json.Unmarshal(call.Arguments, &args) != nil {
			return deny
		}
		if _, err := workspace.RelativeReadPath(args.Path); err != nil {
			return deny
		}
		return policy.Verdict{Decision: policy.Allow, Reason: "Web confined read"}
	}
	return nil
}

// Kept local to avoid any unchecked addition in execution-side evidence.
func checkedUsageTotal(u session.Usage) (int, error) {
	if u.PromptTokens < 0 || u.CompletionTokens < 0 || u.PromptTokens > math.MaxInt-u.CompletionTokens {
		return 0, ErrConfig
	}
	return u.PromptTokens + u.CompletionTokens, nil
}
