package executor

// Phase 0 probe only: exercise the existing Harness and platform primitives
// without registering an HTTP mode, changing production authorization, or
// treating a scripted result as evidence of a working Web adapter.
import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/harness"
	"github.com/caogenwang/go-tiny-claw/internal/observability"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

type phase0Tool struct {
	name, definition, reply string
	meta                    schema.SideEffect
	effect                  bool
	calls                   atomic.Int32
}

func (t *phase0Tool) Name() string { return t.name }
func (t *phase0Tool) Definition() schema.ToolDefinition {
	return schema.ToolDefinition{Name: t.definition, Description: "synthetic read", InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false}`)}
}
func (t *phase0Tool) Spec() tools.ToolSpec  { return tools.ToolSpec{SideEffect: t.effect} }
func (t *phase0Tool) Meta() schema.ToolMeta { return schema.ToolMeta{SideEffect: t.meta} }
func (t *phase0Tool) Execute(ctx context.Context, _ json.RawMessage) (string, error) {
	t.calls.Add(1)
	return t.reply, ctx.Err()
}

// No compatibility injection path: only a trusted factory can supply actual
// instances. Matching names in a separately supplied Business is not enough.
func phase0Freeze(env Environment, work string, manifest []string, factory func() []tools.BaseTool, adapter policy.Func) (business.Business, error) {
	if env.Business.Tools != nil || env.Artifacts != nil {
		return business.Business{}, ErrConfig
	}
	// Exercise the real path checks with no tools (the current Web gate does
	// not grant the synthetic tools); the separate allowlist below is test-only.
	if err := validateEnvironment(&env, work); err != nil {
		return business.Business{}, err
	}
	if (len(manifest) == 0) != (factory == nil) || (factory != nil && adapter == nil) {
		return business.Business{}, ErrConfig
	}
	var admitted []tools.BaseTool
	if factory != nil {
		admitted = slices.Clone(factory())
		if len(admitted) != len(manifest) {
			return business.Business{}, ErrConfig
		}
	}
	allowed := make(map[string]bool, len(admitted))
	for i, entry := range admitted {
		// Phase 0 only accepts its concrete synthetic fixture type.
		tool, ok := entry.(*phase0Tool)
		if !ok || tool == nil || !slices.Contains([]string{"fixture_material", "fixture_rule"}, tool.Name()) || tool.Name() != manifest[i] || tool.Definition().Name != tool.Name() || allowed[tool.Name()] || tool.Spec().SideEffect || tool.Meta().SideEffect != schema.SideEffectRead {
			return business.Business{}, ErrConfig
		}
		allowed[tool.Name()] = true
	}
	env.Business.Tools = func(string) []tools.BaseTool { return slices.Clone(admitted) }
	env.Business.Policy = func(ctx context.Context, call policy.Call) policy.Verdict {
		var obj map[string]json.RawMessage
		deny := policy.Verdict{Decision: policy.Deny, Reason: "phase0 bound read only"}
		if ctx.Err() != nil || !call.Known || call.SideEffect || !allowed[call.Tool] || json.Unmarshal(call.Arguments, &obj) != nil || obj == nil || len(obj) != 0 {
			return deny
		}
		if v := adapter(ctx, call); v.Decision == policy.Allow {
			return v
		}
		return deny
	}
	return env.Business, nil
}

func phase0PrivateDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "private")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestBusinessPhase0ToolAdmission(t *testing.T) {
	work, trace := phase0PrivateDir(t), phase0PrivateDir(t)
	makeTool := func(n string) *phase0Tool {
		return &phase0Tool{name: n, definition: n, meta: schema.SideEffectRead}
	}
	for _, tc := range []string{"valid", "same_name_injection", "extra", "write", "wrong_definition", "unknown", "subagent"} {
		t.Run(tc, func(t *testing.T) {
			first, second := makeTool("fixture_material"), makeTool("fixture_rule")
			manifest := []string{first.name, second.name}
			list := []tools.BaseTool{first, second}
			env := Environment{TraceDir: trace}
			switch tc {
			case "same_name_injection":
				env.Business.Tools = func(string) []tools.BaseTool { return []tools.BaseTool{makeTool(first.name), second} }
			case "extra":
				list = append(list, makeTool("fixture_rule"))
			case "write":
				first.effect = true
			case "wrong_definition":
				second.definition = "not_fixture_rule"
			case "unknown":
				list[1], manifest[1] = makeTool("load_skill"), "load_skill"
			case "subagent":
				env.Business.EnableSubagent = true
			}
			built := 0
			b, err := phase0Freeze(env, work, manifest, func() []tools.BaseTool { built++; return list }, func(_ context.Context, c policy.Call) policy.Verdict {
				if c.Tool == second.name {
					return policy.Verdict{Decision: policy.Ask}
				}
				return policy.Verdict{Decision: policy.Allow}
			})
			if tc != "valid" {
				if !errors.Is(err, ErrConfig) {
					t.Fatalf("expected rejection: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			list[0] = makeTool(first.name)
			copyOfTools := b.Tools(work)
			copyOfTools[1] = nil
			if !slices.Equal(b.Tools(work), []tools.BaseTool{first, second}) || built != 1 {
				t.Fatal("tool instances were replaced or constructed again")
			}
			for _, tc := range []struct {
				name, args string
				want       policy.Decision
			}{{first.name, ` { } `, policy.Allow}, {first.name, `null`, policy.Deny}, {first.name, `{"case":"other"}`, policy.Deny}, {second.name, `{}`, policy.Deny}} {
				if got := b.Policy(t.Context(), policy.Call{Tool: tc.name, Known: true, Arguments: json.RawMessage(tc.args)}); got.Decision != tc.want {
					t.Fatalf("tool policy %q %s: %v", tc.name, tc.args, got)
				}
			}
		})
	}
}

type phase0Provider func([]schema.Message, []schema.ToolDefinition) (*schema.Message, error)

func (p phase0Provider) Generate(_ context.Context, m []schema.Message, d []schema.ToolDefinition) (*schema.Message, error) {
	return p(m, d)
}

func TestBusinessPhase0HarnessIntervalsAndIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	work := filepath.Join(t.TempDir(), "work")
	const model, sid = "phase0-scripted", "s_businessprobe001"
	newHistory := func(dir, id string) *storeFixture {
		t.Helper()
		s := &storeFixture{}
		if _, err := s.Append(ctx, 0, session.TypeSessionStart, session.SessionStart{ID: id, WorkDir: dir, Model: model, FormatVersion: session.FormatVersion}); err != nil {
			t.Fatal(err)
		}
		return s
	}
	mainHistory := newHistory(work, sid)
	var parentEnd int64
	for _, stage := range []string{"route", "readonly", "next_request"} {
		t.Run(stage, func(t *testing.T) {
			dir, id, store := work, sid, mainHistory
			if stage == "next_request" {
				dir, id = phase0PrivateDir(t), "s_businessprobe002"
				store = newHistory(dir, id)
			} else {
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := os.Remove(dir); err != nil { // must still be empty
						t.Error(err)
					}
				}()
			}
			trace := phase0PrivateDir(t)
			defer func() {
				if err := os.Remove(trace); err != nil {
					t.Error(err)
				}
			}()
			env := Environment{Business: business.Business{Name: "phase0"}, TraceDir: trace}
			prompt := "route-user-marker"
			calls, traces, spills := 0, 0, 0
			var manifest []string
			var factory func() []tools.BaseTool
			var material, rule *phase0Tool
			if stage == "readonly" {
				prompt = "fixed-derived-task"
				manifest = []string{"fixture_material", "fixture_rule"}
				material = &phase0Tool{name: manifest[0], definition: manifest[0], meta: schema.SideEffectRead, reply: "private-material-marker"}
				rule = &phase0Tool{name: manifest[1], definition: manifest[1], meta: schema.SideEffectRead, reply: strings.Repeat("x", 9_000)}
				factory = func() []tools.BaseTool { return []tools.BaseTool{material, rule} }
			} else if stage == "next_request" {
				prompt = "next-user-message"
			}
			bn, err := phase0Freeze(env, dir, manifest, factory, policy.AllowAll)
			if err != nil {
				t.Fatal(err)
			}
			before, err := store.Head(ctx)
			if err != nil || stage == "readonly" && before != parentEnd {
				t.Fatalf("wrong probe interval start: %d %v", before, err)
			}
			sess, err := session.OpenWithStore(ctx, store)
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Close()
			rid := "r_phase0_" + stage
			result, err := harness.Run(ctx, bn, harness.Options{
				RunID: rid, WorkDir: dir, SessionID: id, Model: model, Prompt: prompt, MaxTurns: 4,
				OpenSession: func(context.Context) (*session.Session, bool, error) { return sess, true, nil },
				TraceOutput: func(context.Context, *observability.Span) error { traces++; return nil },
				SpillOutput: func(context.Context, string, string) (string, error) {
					spills++
					return "", errors.New("probe output bound")
				},
				Verification: &harness.VerificationPlan{Kind: "json", RequiredKeys: []string{"kind"}},
				Provider: phase0Provider(func(messages []schema.Message, defs []schema.ToolDefinition) (*schema.Message, error) {
					calls++
					var names []string
					for _, definition := range defs {
						names = append(names, definition.Name)
					}
					if !slices.Equal(names, manifest) {
						return nil, errors.New("unexpected model tool list")
					}
					msg := &schema.Message{Role: schema.RoleAssistant, Content: `{"kind":"probe"}`, Usage: &schema.Usage{PromptTokens: 2, CompletionTokens: 1}}
					history, _ := json.Marshal(messages)
					if stage == "next_request" && (strings.Contains(string(history), "route-user-marker") || strings.Contains(string(history), "private-material-marker")) {
						return nil, errors.New("prior history crossed isolated store")
					}
					if stage == "readonly" && calls == 1 {
						if !strings.Contains(string(history), "route-user-marker") || !strings.Contains(string(history), prompt) {
							return nil, errors.New("derived run did not use the expected same-session context")
						}
						msg.Content = ""
						msg.ToolCalls = []schema.ToolCall{
							{ID: "good", Name: manifest[0], Arguments: json.RawMessage(`{}`)},
							{ID: "badarg", Name: manifest[0], Arguments: json.RawMessage(`{"case":"unbound"}`)},
							{ID: "oversized", Name: manifest[1], Arguments: json.RawMessage(`{}`)},
						}
					}
					return msg, nil
				}),
			})
			if err != nil || result == nil || traces != 1 {
				t.Fatalf("harness probe: result present %t, trace calls %d, error %v", result != nil, traces, err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 0 {
				t.Fatalf("unexpected workdir spill: %d %v", len(entries), err)
			}
			entries, err = os.ReadDir(trace)
			if err != nil || len(entries) != 0 {
				t.Fatalf("unexpected trace files: %d %v", len(entries), err)
			}
			committed, err := sess.Events(ctx)
			if err != nil || int64(len(committed)) < before+2 {
				t.Fatalf("no committed interval: %v", err)
			}
			end := int64(len(committed))
			interval := committed[before:]
			if stage == "route" {
				parentEnd = end
			}
			var usage run.UsageAccumulator
			var failed, succeeded int
			for i, ev := range interval {
				if ev.Seq != before+int64(i)+1 || usage.Add(ev) != nil {
					t.Fatal("invalid committed sequence or usage")
				}
				if ev.Type == session.TypeToolResult {
					var receipt session.ToolResult
					if err := ev.Decode(&receipt); err != nil {
						t.Fatal(err)
					}
					if receipt.IsError {
						failed++
					} else {
						succeeded++
					}
				}
			}
			if stage == "readonly" && (succeeded != 1 || failed != 2 || spills != 1 || material.calls.Load() != 1 || rule.calls.Load() != 1) {
				t.Fatalf("wrong tool outcomes: %d succeeded, %d failed, %d spills", succeeded, failed, spills)
			}
			recorded, err := usage.Snapshot()
			if err != nil || recorded.PromptTokens == nil || recorded.CompletionTokens == nil || *recorded.PromptTokens != int64(calls*2) || *recorded.CompletionTokens != int64(calls) {
				t.Fatalf("wrong per-Run usage: %+v, %v", recorded, err)
			}
			var terminal session.SessionEnd
			if err := interval[len(interval)-1].Decode(&terminal); err != nil || terminal.Run == nil || terminal.Run.ID != rid || terminal.Run.Verification != session.Passed {
				t.Fatalf("missing real verified ending: %+v %v", terminal, err)
			}
			if err := sess.Close(); err != nil {
				t.Fatal(err)
			}
			// Simulate evaluating precomputed content only against real Harness
			// endings plus the actual platform completion function.
			for _, c := range []struct {
				status         string
				closed, failed bool
				want           string
			}{{run.Running, true, false, run.Succeeded}, {run.Running, true, true, run.Failed}, {run.Running, false, false, run.Interrupted}, {run.CancelRequested, true, false, run.Succeeded}} {
				got, _, err := run.Completion(c.status, before, end, interval[len(interval)-2:], run.CompletionEvidence{ExecutorStopped: true, CloseConfirmed: c.closed, ExecutionFailed: c.failed})
				if err != nil || got != c.want {
					t.Fatalf("completion probe %s => %s, want %s: %v", c.status, got, c.want, err)
				}
			}
			// Reopening the fixture, not the prior Session object, models the
			// next authorized owner of the same retained event prefix.
			if stage == "route" {
				mainHistory = &storeFixture{events: slices.Clone(committed)}
			}
		})
	}
}

func TestBusinessPhase0OrdinaryTraceAfterBusinessQuota(t *testing.T) {
	// Saturate a tiny test-only business directory pool without allocating from
	// the real ordinary pool. The ordinary path runs the actual executor and
	// its production artifact authorization using a scripted backend/fixture DB.
	root := t.TempDir()
	reserved := filepath.Join(root, "business-slot")
	if err := os.Mkdir(reserved, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(reserved, 0700); !errors.Is(err, os.ErrExist) {
		t.Fatalf("business slot already reserved: %v", err)
	}
	authorize, _, _, _, _, ordinary, traceRoot := allocatedAuthorizationFixture(t, "ordinary fixture", nil)
	b := &backendFixture{}
	confinedReadBackend(b, nil)
	e, repo, _ := executorFixture(t, b, nil)
	setArtifactClaim(t, repo, ordinary)
	e.authorize = authorize
	out, err := e.Execute(t.Context(), ordinary)
	if err != nil || out.Snapshot.Status != run.Succeeded || b.calls.Load() != 2 {
		t.Fatalf("ordinary execution after business pool saturation: %+v %v", out, err)
	}
	assertArtifactState(t, traceRoot, ordinary.Binding.RunID, "sealed")
	entries, err := os.ReadDir(filepath.Join(traceRoot, "_records"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("ordinary allocator should contain only its own run: %d %v", len(entries), err)
	}
}
