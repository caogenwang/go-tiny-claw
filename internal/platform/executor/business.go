package executor

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	ctxpkg "github.com/caogenwang/go-tiny-claw/internal/context"
	"github.com/caogenwang/go-tiny-claw/internal/platform/modelcall"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// BusinessConfig is trusted deployment configuration, never input from the
// browser or a model. Verify must honor ctx, use only the supplied committed
// interval and trusted server-side state, and produce a pending candidate, not
// publish or allocate a child itself. Main is independent of the chat backend.
type BusinessConfig struct {
	Registry    *BusinessRegistry
	RoutePrompt business.PromptLayers
	Verify      func(context.Context, storage.ClaimedRun, storage.ClaimedEvidence) (*storage.BusinessCandidate, error)
	Root        string
	Main        modelcall.Spec
}

// BusinessRepository extends the same bound repository and permit; it cannot
// inherit chat finalization. A nil candidate means no verified publication,
// not that the real session end may be omitted or replaced.
type BusinessRepository interface {
	Repository
	ReadClaimedEvidence(context.Context, storage.ClaimedRun) (storage.ClaimedEvidence, error)
	FinalizeBusinessRun(context.Context, storage.ClaimedRun, run.CompletionEvidence, int64, *storage.BusinessCandidate) (run.Snapshot, error)
	ReleaseBusinessAllocation(context.Context, storage.ClaimedRun) error
}

const (
	businessRouteTokens    = 120000
	businessReadOnlyTokens = 240000
	businessSystemBytes    = 16 << 10
	businessAnswerBytes    = 16 << 10
	businessMaxOutput      = 4096
	businessToolCalls      = 4 // Per readonly response, including denied calls.
	businessToolArgs       = 1024
	businessBindingBytes   = 4096
	businessDraftBytes     = 2048
	businessResultBytes    = 4096
)

// Lifetime event payload bound (parent + child): no thinking, compression,
// Skill, replies through Reporter, subagent or inbox. Each stage writes <=1
// sys/prompt (16 KiB raw plus hash), <=1 user/message (2 KiB raw), one real
// session/end and <=1/2 turn start/end pairs. The metadata-only events are
// comfortably bounded by 4 KiB each EXCEPT the turn/end checkpoint, bounded by
// its own 64 KiB validation plus <4 KiB wrapper (verification has fixed codes
// and key); it also cannot bootstrap an old, untrusted checkpoint in this session.
// Each of the <=3 assistant successes/errors contains at most 16 KiB text,
// four (128 B id + 128 B name + 1024 B JSON arguments) and <4 KiB metadata.
// Each of the <=8 dispatched OR denied calls produces one policy decision and
// one tool result; inline result is at most 8000 B plus <192 B fixed failure
// preview suffix, with constant policy reasons, no artifact/Skill/image/children.
// JSON escaping costs at most 6 bytes per input byte (including UTF-8 repair);
// pessimistically count even RawMessage arguments at 6x. With generous round-up,
// the initial and per-stage events (initial session/start 8 KiB, 2*(104+16+4)
// KiB), turn boundaries (3*(4+68) KiB), assistant (3*132 KiB), and tool/policy
// (8*(56+4) KiB) sum to 1348 KiB, <4 MiB. This caps serialized event data,
// not physical DB space. The remaining >2.6 MiB leaves ample room for bounded run
// input, bindings, drafts, candidate/DTO and metadata. Oversize model replies
// fail before the assistant event; tool previews are error results, not receipts.

var (
	businessCallLabel    = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	errBusinessForbidden = errors.New("claimed business capability is not authorized")
)

func configureBusiness(repo Repository, c *BusinessConfig) (*BusinessConfig, *os.Root, error) {
	if c.Registry == nil || c.Verify == nil || !validModelSpec(c.Main) || len(c.RoutePrompt.SkillBindings) != 0 {
		return nil, nil, ErrConfig
	}
	if _, ok := repo.(BusinessRepository); !ok {
		return nil, nil, ErrConfig
	}
	root, err := inspectBusinessRoot(c.Root)
	if err != nil {
		return nil, nil, err
	}
	cfg := *c
	cfg.RoutePrompt.SkillBindings = nil
	return &cfg, root, nil
}

func validBusinessJSON(raw json.RawMessage, limit int) bool {
	return len(raw) == 0 || len(raw) <= limit && utf8.Valid(raw) && json.Valid(raw)
}

func (e *Executor) businessClaim(c storage.ClaimedRun) (run.BusinessAllowance, error) {
	b := c.Business
	if e.config.Business == nil || c.BeforeSeq < 1 || len(c.Prompt) > storage.BusinessPromptBytes || !utf8.ValidString(c.Prompt) || strings.TrimSpace(c.Prompt) == "" ||
		c.WorkDir != filepath.Join(e.config.Business.Root, c.SessionID, "work") || b.AcceptedAt.IsZero() ||
		!b.Budget.Deadline.After(b.AcceptedAt) || !validBusinessJSON(b.Binding, businessBindingBytes) || !validBusinessJSON(b.Draft, businessDraftBytes) {
		return run.BusinessAllowance{}, storage.ErrExecution
	}
	alloc, err := base64.RawURLEncoding.Strict().DecodeString(b.AllocationID)
	if err != nil || len(alloc) != 32 || len(b.AllocationID) != 43 {
		return run.BusinessAllowance{}, storage.ErrExecution
	}
	budget := b.Budget
	if budget.Root.Calls != 3 || budget.Route.Calls != 1 || budget.ReadOnly.Calls != 2 || budget.Root.Tokens > businessRouteTokens+businessReadOnlyTokens || budget.Route.Tokens > businessRouteTokens || budget.ReadOnly.Tokens > businessReadOnlyTokens {
		return run.BusinessAllowance{}, storage.ErrExecution
	}
	allowance, _, err := budget.ForStage(b.Stage, b.AcceptedAt)
	if err != nil {
		return run.BusinessAllowance{}, errors.Join(storage.ErrExecution, err)
	}
	key := Capability{b.Capability, b.CapabilityVersion}
	if key != (Capability{}) && (!businessIdentifier.MatchString(key.Name) || key.Version == 0) {
		return run.BusinessAllowance{}, storage.ErrExecution
	}
	switch b.Stage {
	case run.BusinessRoute:
		if len(b.Binding) != 0 {
			return run.BusinessAllowance{}, storage.ErrExecution
		}
	case run.BusinessReadOnly:
		if key == (Capability{}) || len(b.Binding) == 0 || len(b.Draft) != 0 {
			return run.BusinessAllowance{}, storage.ErrExecution
		}
	}
	return allowance, nil
}

// Freeze the trusted dynamic layer once. Check the actual composed prompt,
// including the kernel layer, BEFORE Harness can write sys/prompt to the Store.
func freezeBusinessPrompt(layers *business.PromptLayers, work string) error {
	if layers.Dynamic != nil {
		dynamic := layers.Dynamic(business.State{WorkDir: work})
		layers.Dynamic = func(business.State) string { return dynamic }
	}
	v := ctxpkg.Compose(business.State{WorkDir: work}, *layers).Content
	if len(v) > businessSystemBytes || !utf8.ValidString(v) {
		return ErrConfig
	}
	return nil
}

// Decoration is non-streaming and leaves the trusted backend responsible for
// upstream output and response-wire bounds. A decoded cap, independent of token
// counting, is necessary for the event byte proof. Preserve Reply's resources
// and use the original message for lease settlement even when rejecting it.
type businessBackend struct {
	modelcall.Backend
	maxCalls int
}

func (b businessBackend) GenerateBounded(ctx context.Context, msgs []schema.Message, tools []schema.ToolDefinition, output int) (modelcall.Reply, error) {
	r, err := b.Backend.GenerateBounded(ctx, msgs, tools, output)
	if err != nil || r.Message == nil {
		return r, err
	}
	m := r.Message
	if len(m.Content) > businessAnswerBytes || len(m.ToolCalls) > businessToolCalls {
		return r, modelcall.ErrModelResponseSize
	}
	if !utf8.ValidString(m.Content) || len(m.ToolCalls) > b.maxCalls {
		return r, modelcall.ErrModelProtocol
	}
	seen := make(map[string]bool, len(m.ToolCalls))
	for _, call := range m.ToolCalls {
		if len(call.Arguments) > businessToolArgs {
			return r, modelcall.ErrModelResponseSize
		}
		if !businessCallLabel.MatchString(call.ID) || !businessCallLabel.MatchString(call.Name) || seen[call.ID] || len(call.Arguments) == 0 || !validBusinessJSON(call.Arguments, businessToolArgs) {
			return r, modelcall.ErrModelProtocol
		}
		seen[call.ID] = true
	}
	return r, nil
}

func (c *BusinessConfig) spec(stage run.BusinessStage) modelcall.Spec {
	spec := c.Main
	limit := 0
	if stage == run.BusinessReadOnly {
		limit = businessToolCalls
	}
	spec.Backend = businessBackend{spec.Backend, limit}
	spec.OutputLimit = min(spec.OutputLimit, businessMaxOutput)
	return spec
}

func copyBusinessClaim(claim storage.ClaimedRun) storage.ClaimedRun {
	copy := *claim.Business
	copy.Binding, copy.Draft = slices.Clone(copy.Binding), slices.Clone(copy.Draft)
	claim.Business = &copy
	return claim
}

func businessObject(raw json.RawMessage, limit int) map[string]json.RawMessage {
	var fields map[string]json.RawMessage
	if len(raw) > 0 && validBusinessJSON(raw, limit) {
		_ = json.Unmarshal(raw, &fields)
	}
	return fields
}

func (c *BusinessConfig) pendingBusiness(claim storage.ClaimedRun, v *storage.BusinessCandidate) *storage.BusinessCandidate {
	if v == nil || !businessIdentifier.MatchString(v.Kind) {
		return nil
	}
	b := claim.Business
	if len(v.Preparation) != 0 && (b.Stage != run.BusinessReadOnly || len(businessObject(v.Preparation, businessResultBytes)) == 0) {
		return nil
	}
	key := Capability{v.Capability, v.CapabilityVersion}
	if _, ok := c.Registry.entries[key]; !ok || b.Capability != "" && key != (Capability{b.Capability, b.CapabilityVersion}) {
		return nil
	}
	switch {
	case b.Stage == run.BusinessRoute && v.Kind == "needs_input":
		fields := businessObject(v.Data, businessResultBytes)
		var missing []string
		if len(fields) != 1 || json.Unmarshal(fields["missing"], &missing) != nil || len(missing) == 0 || len(missing) > 16 ||
			businessObject(v.Draft, businessDraftBytes) == nil || len(v.Binding) != 0 || v.ChildPrompt != "" {
			return nil
		}
		for _, name := range missing {
			if !businessIdentifier.MatchString(name) {
				return nil
			}
		}
	case b.Stage == run.BusinessRoute && v.Kind == "routed":
		if len(v.Data)+len(v.Draft) != 0 || businessObject(v.Binding, businessBindingBytes) == nil ||
			len(v.ChildPrompt) > storage.BusinessPromptBytes || !utf8.ValidString(v.ChildPrompt) || strings.TrimSpace(v.ChildPrompt) == "" {
			return nil
		}
	case b.Stage == run.BusinessReadOnly:
		if v.Kind == "routed" || v.Kind == "needs_input" || v.Kind == "unavailable" || v.ChildPrompt != "" || len(v.Binding)+len(v.Draft) != 0 || businessObject(v.Data, businessResultBytes) == nil {
			return nil
		}
		// Postgres marshals the projection again. RawMessage is not verbatim
		// under json.Marshal: literal <, > and & (among others) expand. Bound
		// the escaped data too, leaving space for its publication envelope.
		if escaped, err := json.Marshal(v.Data); err != nil || len(escaped) > businessResultBytes {
			return nil
		}
	default:
		return nil
	}
	copy := *v
	copy.Data, copy.Draft, copy.Binding = slices.Clone(v.Data), slices.Clone(v.Draft), slices.Clone(v.Binding)
	copy.Preparation = slices.Clone(v.Preparation)
	return &copy
}

// The bounded evidence read must agree with the still-open Session's last
// observed sequence. DB/binding/read failures must not masquerade as an adapter
// precheck failure. A late or over-limit precheck is not a new execution failure.
func (e *Executor) verifyBusiness(ctx context.Context, repo BusinessRepository, claim storage.ClaimedRun, endSeq int64) (*storage.BusinessCandidate, error) {
	if !claim.Business.Authorized || ctx.Err() != nil {
		return nil, nil
	}
	check, cancel := context.WithTimeout(ctx, e.config.OperationTimeout)
	defer cancel()
	committed, err := repo.ReadClaimedEvidence(check, claim)
	if err != nil {
		switch {
		case errors.Is(err, storage.ErrClaimEvidenceTooLarge), errors.Is(err, context.DeadlineExceeded), check.Err() != nil && errors.Is(err, check.Err()):
			return nil, nil
		default:
			return nil, err
		}
	}
	if !validBusinessEvidence(claim, committed, endSeq) {
		return nil, storage.ErrExecution
	}
	if check.Err() != nil {
		return nil, nil
	}
	v, err := e.config.Business.Verify(check, copyBusinessClaim(claim), committed)
	if err != nil || check.Err() != nil {
		return nil, nil
	}
	return e.config.Business.pendingBusiness(claim, v), nil
}

func validBusinessEvidence(claim storage.ClaimedRun, proof storage.ClaimedEvidence, endSeq int64) bool {
	events := proof.Events
	if proof.EndSeq != endSeq || endSeq <= claim.BeforeSeq || int64(len(events)) != endSeq-claim.BeforeSeq || len(events) < 3 {
		return false
	}
	for i, event := range events {
		if event.Seq != claim.BeforeSeq+int64(i)+1 {
			return false
		}
	}
	action, turn, end := events[len(events)-3], events[len(events)-2], events[len(events)-1]
	var actionData session.AssistantMessage
	var turnData session.TurnEnd
	var endData session.SessionEnd
	return action.Type == session.TypeAssistantMessage && action.Decode(&actionData) == nil && actionData.Phase == session.PhaseAction && len(actionData.ToolCalls) == 0 &&
		turn.Type == session.TypeTurnEnd && turn.Decode(&turnData) == nil && turnData.Turn > 0 && turnData.Reason == session.ReasonModelStopped &&
		turnData.Verification != nil && turnData.Verification.Status == session.Passed && turnData.Verification.Kind == "json" && turnData.Verification.ActionSeq == action.Seq &&
		end.Type == session.TypeSessionEnd && end.Decode(&endData) == nil && endData.Reason == turnData.Reason && endData.Run != nil &&
		endData.Run.ID == claim.Binding.RunID && endData.Run.Status == "completed" && endData.Run.Verification == session.Passed
}

func (e *Executor) executionContext(root context.Context, claim storage.ClaimedRun) (context.Context, context.CancelFunc) {
	if claim.Business == nil {
		return context.WithTimeoutCause(root, e.config.MaxDuration, errRunDeadline)
	}
	return context.WithDeadlineCause(root, minTime(time.Now().Add(e.config.MaxDuration), claim.Business.Budget.Deadline), errRunDeadline)
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func (e *Executor) prepareBusiness(ctx context.Context, claim storage.ClaimedRun, dirs *businessWorkspace) (business.Business, error) {
	b := claim.Business
	key := Capability{}
	var binding json.RawMessage
	if b.Stage == run.BusinessReadOnly {
		if !b.Authorized {
			return business.Business{}, errBusinessForbidden
		}
		key, binding = Capability{b.Capability, b.CapabilityVersion}, b.Binding
		entry, ok := e.config.Business.Registry.entries[key]
		if !ok || entry.RequiresSelection != b.SelectionRequested ||
			(b.SelectionRequested && (b.Grant.Capability != key.Name || !b.Grant.MatchesBinding(binding))) {
			return business.Business{}, errBusinessForbidden
		}
	}
	if err := ctx.Err(); err != nil {
		return business.Business{}, err
	}
	if err := dirs.prepare(); err != nil {
		return business.Business{}, errors.Join(ErrArtifactsUnconfirmed, err)
	}
	trace := filepath.Join(e.config.Business.Root, claim.SessionID, b.AllocationID)
	prepared, err := e.config.Business.Registry.Prepare(ctx, claim.Owner, claim.WorkDir, trace, key, binding, e.config.Business.RoutePrompt)
	if err != nil {
		return business.Business{}, err
	}
	if err := freezeBusinessPrompt(&prepared.Prompt, claim.WorkDir); err != nil {
		return business.Business{}, err
	}
	if err := dirs.confirmEmpty(); err != nil {
		return business.Business{}, errors.Join(ErrArtifactsUnconfirmed, err)
	}
	return prepared, ctx.Err()
}
