package harness

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/provider"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/skills"
	builtin "github.com/caogenwang/go-tiny-claw/skills"
)

func testCatalog(t *testing.T, dir string) *skills.Registry {
	t.Helper()
	r, issues, err := skills.Build(skills.Embedded(builtin.Files()), skills.Workspace(dir))
	if err != nil || len(issues) > 0 {
		t.Fatal(issues, err)
	}
	return r
}

func TestSkillRunAssembly(t *testing.T) {
	for _, tt := range []struct {
		prompt, rest string
		mode         skills.Mode
	}{
		{"/system:architecture-outline task", "task", skills.Explicit},
		{"/architecture-outline", "/architecture-outline", skills.Explicit},
		{"架构文字提纲", "架构文字提纲", skills.Automatic},
		{"ordinary", "ordinary", ""},
	} {
		dir := t.TempDir()
		catalog := testCatalog(t, dir)
		p := &provider.MockProvider{Responses: []provider.MockResponse{provider.TextResponse("ok")}}
		res, err := Run(t.Context(), business.Business{Prompt: business.PromptLayers{Playbook: "PLAN"}}, Options{WorkDir: dir, SessionID: "s", Model: "m", Prompt: tt.prompt, Provider: p, Skills: catalog, EnableSkillTool: true})
		if err != nil {
			t.Fatal(err)
		}
		events, err := res.Session.Events(t.Context())
		res.Session.Close()
		if err != nil {
			t.Fatal(err)
		}
		entry, _ := catalog.Lookup("architecture-outline")
		sys := p.Calls[0][0].Content
		if !strings.Contains(sys, "PLAN") || !strings.Contains(sys, entry.ID) || strings.Contains(sys, entry.Body) != (tt.mode != "") || p.Calls[0][1].Content != tt.rest {
			t.Fatal(tt.prompt, sys)
		}
		var turn session.TurnStart
		for _, e := range events {
			if e.Type == session.TypeTurnStart {
				if err := e.Decode(&turn); err != nil {
					t.Fatal(err)
				}
			}
		}
		if !turn.RunStart || (tt.mode != "" && (len(turn.Skills) != 1 || turn.Skills[0].Mode != tt.mode || turn.Skills[0].Digest != entry.Digest || turn.Skills[0].Version != entry.Version)) {
			t.Fatal(turn)
		}
	}
}

func TestSkillFailClosedAndOptIn(t *testing.T) {
	dir := t.TempDir()
	folder := filepath.Join(dir, ".claw", "skills", "local")
	if err := os.MkdirAll(folder, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "SKILL.md"), []byte("PRIVATE"), 0600); err != nil {
		t.Fatal(err)
	}
	p := &provider.MockProvider{Responses: []provider.MockResponse{provider.TextResponse("ok")}}
	opts := Options{WorkDir: dir, SessionID: "s", Model: "m", Prompt: "/absent task", Provider: p, Skills: testCatalog(t, dir)}
	if res, err := Run(t.Context(), business.Business{}, opts); !errors.Is(err, skills.ErrMissing) || res != nil || len(p.Calls) != 0 {
		t.Fatal(err)
	}
	opts.Skills = nil
	opts.Prompt = "/local task"
	res, err := Run(t.Context(), business.Business{}, opts)
	if err != nil {
		t.Fatal(err)
	}
	res.Session.Close()
	if strings.Contains(p.Calls[0][0].Content, "PRIVATE") || p.Calls[0][1].Content != opts.Prompt {
		t.Fatal("implicit workspace discovery")
	}
}

func TestSkillLongObservationReplay(t *testing.T) {
	dir := t.TempDir()
	folder := filepath.Join(dir, ".claw", "skills", "long")
	if err := os.MkdirAll(folder, 0700); err != nil {
		t.Fatal(err)
	}
	body := strings.Repeat("x", 8658)
	file := filepath.Join(folder, "SKILL.md")
	if err := os.WriteFile(file, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	load := provider.MockResponse{Message: &schema.Message{Role: schema.RoleAssistant, ToolCalls: []schema.ToolCall{{ID: "load", Name: "load_skill", Arguments: json.RawMessage(`{"name":"long"}`)}}}}
	p := &provider.MockProvider{Responses: []provider.MockResponse{load, load, provider.TextResponse("ok"), provider.TextResponse("done")}}
	opts := Options{WorkDir: dir, SessionID: "s", Model: "m", Prompt: "task", Provider: p, Skills: testCatalog(t, dir), EnableSkillTool: true, SpillOutput: func(context.Context, string, string) (string, error) { t.Error("unexpected spill"); return "", nil }}
	res, err := Run(t.Context(), business.Business{}, opts)
	if err != nil {
		t.Fatal(err)
	}
	events, err := res.Session.Events(t.Context())
	res.Session.Close()
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, e := range events {
		if e.Type == session.TypeToolResult {
			var d session.ToolResult
			if err := e.Decode(&d); err != nil {
				t.Fatal(err)
			}
			if len(d.Skills) > 0 {
				count++
				if d.Output != body || d.Skills[0].Mode != skills.Model || d.Skills[0].ID != "workspace:long" {
					t.Fatal("wrong binding")
				}
			}
		}
	}
	if count != 1 || p.Calls[1][3].Content != body || p.Calls[1][3].ToolCallID != "load" {
		t.Fatal("missing or repeated long body", count)
	}
	available := func(name string) bool { return name == "load_skill" }
	state, err := InspectLocalTask(dir, "s", opts.Skills, available)
	if err != nil || len(state.Skills) != 1 || state.Skills[0].Mode != skills.Model || state.Config.Model != "m" {
		t.Fatal("lost historical binding", state, err)
	}
	if _, err := InspectLocalTask(dir, "s", opts.Skills.View(nil), available); err == nil {
		t.Fatal("revoked skill accepted")
	}
	if _, err := InspectLocalTask(dir, "s", opts.Skills, nil); err == nil {
		t.Fatal("revoked loader accepted")
	}
	if err := os.WriteFile(file, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, window := range []int{1, 20} {
		msgs, err := session.DeriveMessages(events, session.DeriveOptions{IncludeSystemPrompt: true, MaxMessages: window})
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, m := range msgs {
			n += strings.Count(m.Content, body)
			if window == 1 && m.ToolCallID != "" {
				t.Fatal("orphan")
			}
		}
		if n != 1 {
			t.Fatal("lost snapshot", window, n)
		}
	}
	opts.Skills = testCatalog(t, dir)
	if _, err := InspectLocalTask(dir, "s", opts.Skills, available); err == nil {
		t.Fatal("changed skill silently substituted")
	}
	next, err := Run(t.Context(), business.Business{}, opts)
	if err != nil {
		t.Fatal(err)
	}
	next.Session.Close()
	for _, m := range p.Calls[3] {
		if strings.Contains(m.Content, body) || strings.Contains(m.Content, "changed") {
			t.Fatal("cross-run carryover")
		}
	}
}
