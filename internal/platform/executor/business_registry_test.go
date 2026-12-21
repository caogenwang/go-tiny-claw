package executor

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/harness"
	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/skills"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

func TestBusinessRegistryFreezesExactFactoryAndPolicy(t *testing.T) {
	ctx := t.Context()
	work, trace := phase0PrivateDir(t), phase0PrivateDir(t)
	owner := auth.Principal{TenantID: "tenant", UserID: "owner"}
	key := Capability{Name: "fixture", Version: 1}
	original := &phase0Tool{name: "fixture_read", definition: "fixture_read", meta: schema.SideEffectRead}
	instance := []tools.BaseTool{original}
	manifest := []string{original.Name()}
	calls, builds := 0, 0
	binding := json.RawMessage(`{"scope":"fixture"}`)
	reg, err := NewBusinessRegistry([]BusinessRegistration{{
		Capability: key, ToolNames: manifest,
		Factory: func(_ context.Context, p auth.Principal, raw json.RawMessage) (business.Business, error) {
			calls++
			if p != owner || string(raw) != string(binding) {
				t.Errorf("binding or owner changed")
			}
			raw[0] = 'x'
			return business.Business{
				Tools: func(dir string) []tools.BaseTool {
					builds++
					if dir != work {
						t.Errorf("unexpected work dir")
					}
					return instance
				},
				Policy: func(_ context.Context, c policy.Call) policy.Verdict {
					if string(c.Arguments) == `{}` {
						return policy.Verdict{Decision: policy.Allow}
					}
					return policy.Verdict{Decision: policy.Ask}
				},
			}, nil
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	manifest[0] = "replaced"
	if _, err = reg.Prepare(ctx, owner, work, trace, Capability{Name: key.Name, Version: 2}, binding, business.PromptLayers{}); err == nil {
		t.Fatal("unknown revision accepted")
	}
	route, err := reg.Prepare(ctx, owner, work, trace, Capability{}, nil, business.PromptLayers{})
	if err != nil || route.Tools != nil || route.Policy(ctx, policy.Call{Tool: "read_file", Known: true}).Decision != policy.Deny {
		t.Fatalf("route requires no tools: %v", err)
	}
	b, err := reg.Prepare(ctx, owner, work, trace, key, binding, business.PromptLayers{})
	if err != nil {
		t.Fatal(err)
	}
	instance[0] = &phase0Tool{name: original.Name()}
	b.Tools(work)[0] = nil
	if got := b.Tools(work); len(got) != 1 || got[0] != original || calls != 1 || builds != 1 || binding[0] != '{' {
		t.Fatalf("trusted instances or binding not frozen: builds=%d calls=%d", builds, calls)
	}
	for _, tc := range []struct {
		name string
		args string
		want policy.Decision
	}{{original.Name(), `{}`, policy.Allow}, {original.Name(), `{ }`, policy.Deny}, {original.Name(), `null`, policy.Deny}, {original.Name(), `{"scope":"other"}`, policy.Deny}, {"read_file", `{}`, policy.Deny}} {
		if got := b.Policy(ctx, policy.Call{Tool: tc.name, Known: true, Arguments: json.RawMessage(tc.args)}); got.Decision != tc.want {
			t.Errorf("%s %s: got %+v, want %v", tc.name, tc.args, got, tc.want)
		}
	}
}

func TestBusinessRegistryRefusesUnapprovedAssembly(t *testing.T) {
	ctx := t.Context()
	work, trace := phase0PrivateDir(t), phase0PrivateDir(t)
	owner := auth.Principal{TenantID: "tenant", UserID: "owner"}
	key := Capability{Name: "fixture", Version: 1}
	read := &phase0Tool{name: "fixture_read", definition: "fixture_read", meta: schema.SideEffectRead}
	for _, tc := range []struct {
		name   string
		tools  []tools.BaseTool
		agent  bool
		skills []skills.Binding
	}{
		{"write", []tools.BaseTool{&phase0Tool{name: read.name, definition: read.name, meta: schema.SideEffectRead, effect: true}}, false, nil},
		{"wrong declaration", []tools.BaseTool{&phase0Tool{name: read.name, definition: "other", meta: schema.SideEffectRead}}, false, nil},
		{"extra", []tools.BaseTool{read, read}, false, nil},
		{"typed nil", []tools.BaseTool{(*phase0Tool)(nil)}, false, nil},
		{"subagent", []tools.BaseTool{read}, true, nil},
		{"skills", []tools.BaseTool{read}, false, []skills.Binding{{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg, err := NewBusinessRegistry([]BusinessRegistration{{Capability: key, ToolNames: []string{read.name},
				Factory: func(context.Context, auth.Principal, json.RawMessage) (business.Business, error) {
					return business.Business{EnableSubagent: tc.agent, Prompt: business.PromptLayers{SkillBindings: tc.skills},
						Tools: func(string) []tools.BaseTool { return tc.tools }, Policy: businessReadPolicy(nil, nil)}, nil
				},
			}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = reg.Prepare(ctx, owner, work, trace, key, json.RawMessage(`{}`), business.PromptLayers{}); err == nil {
				t.Fatal("unapproved factory accepted")
			}
		})
	}
}

func TestBusinessHarnessOptionsDisableDefaultOutputs(t *testing.T) {
	if _, err := BusinessHarnessOptions(harness.Options{}); err == nil {
		t.Fatal("would fall back to a local file session")
	}
	base := harness.Options{TraceDir: "unused", MaxTurns: 4, EnableSkillTool: true,
		OpenSession:  func(context.Context) (*session.Session, bool, error) { return nil, false, ErrConfig },
		WrapRegistry: func(r tools.Registry) tools.Registry { return r },
	}
	got, err := BusinessHarnessOptions(base)
	if err != nil || got.TraceDir != "" || got.TraceOutput == nil || got.SpillOutput == nil || got.WrapRegistry != nil || got.EnableSkillTool || got.MaxTurns != 4 || got.Verification == nil || got.Verification.Kind != "json" {
		t.Fatalf("business options not isolated: %v", err)
	}
	if ref, err := got.SpillOutput(t.Context(), "fixture_read", "output"); err != ErrBusinessOutput || ref != "" {
		t.Fatalf("unexpected spill outcome: %q, %v", ref, err)
	}
}
