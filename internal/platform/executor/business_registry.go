package executor

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/harness"
	"github.com/caogenwang/go-tiny-claw/internal/observability"
	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

// Capability identifies a host-selected adapter revision, not a public result
// schema version. The request and the model do not supply the revision.
type Capability struct {
	Name    string
	Version uint32
}

// BusinessRegistration is trusted assembly configuration. Factory must honor
// ctx, validate binding, recheck current access, and construct a fresh Business
// for this run. Tools are only obtained from the factory's returned Business.
type BusinessRegistration struct {
	Capability        Capability
	RequiresSelection bool
	ToolNames         []string
	Factory           func(context.Context, auth.Principal, json.RawMessage) (business.Business, error)
}

type BusinessRegistry struct {
	entries map[Capability]BusinessRegistration
}

var (
	businessIdentifier = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	ErrBusinessOutput  = errors.New("business run does not store oversized tool output")
)

// NewBusinessRegistry copies registration metadata. The registry is immutable
// thereafter; applications must not close over user-supplied factories.
func NewBusinessRegistry(entries []BusinessRegistration) (*BusinessRegistry, error) {
	out := &BusinessRegistry{entries: make(map[Capability]BusinessRegistration, len(entries))}
	for _, entry := range entries {
		if !businessIdentifier.MatchString(entry.Capability.Name) || entry.Capability.Version == 0 || entry.Factory == nil || len(entry.ToolNames) == 0 || len(entry.ToolNames) > 16 {
			return nil, ErrConfig
		}
		if _, exists := out.entries[entry.Capability]; exists {
			return nil, ErrConfig
		}
		entry.ToolNames = slices.Clone(entry.ToolNames)
		seen := make(map[string]bool, len(entry.ToolNames))
		for _, name := range entry.ToolNames {
			if !businessIdentifier.MatchString(name) || seen[name] || name == "spawn_subagent" || name == "load_skill" || name == "read_file" {
				return nil, ErrConfig
			}
			seen[name] = true
		}
		out.entries[entry.Capability] = entry
	}
	return out, nil
}

// Prepare checks the private directories without granting the ordinary read_file
// path. Routes use the zero Capability and have no tools or binding. Read-only
// runs use only instances made by an exact registered version. This seam does
// not grant scheduling authority or open a session.
func (r *BusinessRegistry) Prepare(ctx context.Context, owner auth.Principal, work, trace string, key Capability, binding json.RawMessage, routePrompt business.PromptLayers) (business.Business, error) {
	if r == nil || ctx == nil || !owner.Valid() || !filepath.IsAbs(work) || len(routePrompt.SkillBindings) != 0 {
		return business.Business{}, ErrConfig
	}
	if err := ctx.Err(); err != nil {
		return business.Business{}, err
	}
	if err := validateEnvironment(&Environment{TraceDir: trace}, work); err != nil {
		return business.Business{}, err
	}
	if key == (Capability{}) {
		if len(binding) != 0 {
			return business.Business{}, ErrConfig
		}
		return business.Business{Name: "business-route", Prompt: routePrompt, Policy: businessReadPolicy(nil, nil)}, nil
	}
	entry, found := r.entries[key]
	if !found || len(binding) == 0 || len(binding) > 4096 || !json.Valid(binding) {
		return business.Business{}, ErrConfig
	}
	b, err := entry.Factory(ctx, owner, slices.Clone(binding))
	if err != nil {
		return business.Business{}, err
	}
	if err := ctx.Err(); err != nil {
		return business.Business{}, err
	}
	if b.EnableSubagent || len(b.Prompt.SkillBindings) != 0 || b.Tools == nil || b.Policy == nil {
		return business.Business{}, ErrConfig
	}
	admitted := slices.Clone(b.Tools(work))
	if len(admitted) != len(entry.ToolNames) {
		return business.Business{}, ErrConfig
	}
	allowed := make(map[string]bool, len(admitted))
	for i, tool := range admitted {
		name := entry.ToolNames[i]
		if nilTool(tool) || tool.Name() != name || tool.Definition().Name != name || tool.Spec().SideEffect || tool.Meta().SideEffect != schema.SideEffectRead {
			return business.Business{}, ErrConfig
		}
		allowed[name] = true
	}
	b.Tools = func(string) []tools.BaseTool { return slices.Clone(admitted) }
	b.Policy = businessReadPolicy(allowed, b.Policy)
	return b, nil
}

func nilTool(tool tools.BaseTool) bool {
	if tool == nil {
		return true
	}
	v := reflect.ValueOf(tool)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

func businessReadPolicy(allowed map[string]bool, adapter policy.Func) policy.Func {
	return func(ctx context.Context, call policy.Call) policy.Verdict {
		deny := policy.Verdict{Decision: policy.Deny, Reason: "not an authorized bound read"}
		if ctx.Err() != nil || !call.Known || call.SideEffect || !allowed[call.Tool] || len(call.Arguments) > 1024 {
			return deny
		}
		var args map[string]json.RawMessage
		if json.Unmarshal(call.Arguments, &args) != nil || args == nil || len(args) != 0 {
			return deny
		}
		if verdict := adapter(ctx, call); verdict.Decision == policy.Allow && ctx.Err() == nil {
			return policy.Verdict{Decision: policy.Allow, Reason: "authorized bound read"}
		}
		return deny
	}
}

// BusinessHarnessOptions preserves host budgets while preventing the ordinary
// output, preview, skill and registry injection paths from being used. The
// caller must supply an authorized OpenSession, not the local JSONL default.
func BusinessHarnessOptions(base harness.Options) (harness.Options, error) {
	if base.OpenSession == nil {
		return harness.Options{}, ErrConfig
	}
	base.TraceDir = ""
	base.TraceOutput = func(context.Context, *observability.Span) error { return nil }
	base.SpillOutput = func(context.Context, string, string) (string, error) { return "", ErrBusinessOutput }
	base.Skills, base.EnableSkillTool, base.Approver, base.Inbox = nil, false, nil, nil
	base.WrapRegistry, base.WrapProvider, base.Reporter = nil, nil, nil
	base.OnSession = nil
	base.Thinking, base.SummaryProvider, base.Compact = false, nil, session.CompactPolicy{}
	base.Verification = &harness.VerificationPlan{Kind: "json", RequiredKeys: []string{"kind"}}
	return base, nil
}
