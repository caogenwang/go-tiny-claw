package harness

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/provider"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/skills"
)

func recoverySession(t *testing.T, dir string) *session.Session {
	t.Helper()
	s, err := session.Start(filepath.Join(dir, ".claw", "sessions", "s.jsonl"), "s", dir, "m")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	mustRecord(t, s.AppendSystemPrompt("pinned prompt"))
	mustRecord(t, s.StartRun(1, nil, "run", &session.RunConfig{Model: "m", MaxTurns: 3}))
	mustRecord(t, s.AppendUserMessage("inspect once"))
	return s
}

func mustRecord(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestInspectLocalTaskInterruptedPrefixes(t *testing.T) {
	for _, stop := range []string{"before-request", "before-receipt", "partial", "settled", "checkpoint"} {
		t.Run(stop, func(t *testing.T) {
			dir := t.TempDir()
			s := recoverySession(t, dir)
			mustRecord(t, s.CheckpointTurn(1, session.ReasonContinue))
			mustRecord(t, s.AppendTurnStart(2))
			if stop != "before-request" {
				mustRecord(t, s.AppendAssistantMessage(schema.Message{ToolCalls: []schema.ToolCall{
					{ID: "first", Name: "submit"}, {ID: "second", Name: "write"},
				}}, session.PhaseAction))
			}
			const ref = "artifact:run/output_000001.txt"
			if stop == "partial" || stop == "settled" || stop == "checkpoint" {
				mustRecord(t, s.AppendToolResult(schema.ToolResult{ToolCallID: "second", ArtifactRef: ref}, "write", 1))
			}
			if stop == "settled" || stop == "checkpoint" {
				mustRecord(t, s.AppendToolResult(schema.ToolResult{ToolCallID: "first", IsError: true, ErrorKind: errkind.Timeout}, "submit", 1))
			}
			if stop == "checkpoint" {
				mustRecord(t, s.CheckpointTurn(2, session.ReasonContinue))
			}
			path := s.Path()
			mustRecord(t, s.Close())
			// An incomplete line is not a commit. Inspection must not repair it.
			file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
			mustRecord(t, err)
			_, err = file.WriteString(`{"seq":`)
			mustRecord(t, file.Close())
			mustRecord(t, err)
			before, err := os.ReadFile(path)
			mustRecord(t, err)
			state, err := InspectLocalTask(dir, "s", nil, nil)
			mustRecord(t, err)
			after, err := os.ReadFile(path)
			mustRecord(t, err)
			if !bytes.Equal(before, after) || !state.NeedsReview() || state.Config.MaxTurns != 3 || state.PromptSeq != 2 || state.Checkpoint == nil || state.Checkpoint.Goal != "inspect once" {
				t.Fatal("inconsistent snapshot", state)
			}
			ops := state.Operations
			switch stop {
			case "before-request":
				if len(ops) != 0 {
					t.Fatal(ops)
				}
			case "before-receipt":
				if len(ops) != 2 || ops[0].Status != "unknown" || ops[1].Status != "unknown" || ops[1].ArtifactRef != "" {
					t.Fatal(ops)
				}
			case "partial":
				if len(ops) != 2 || ops[0].Status != "unknown" || ops[1].Status != "success" || ops[1].ArtifactRef != ref || ops[1].ResultSeq <= state.CheckpointSeq {
					t.Fatal(ops)
				}
			case "settled", "checkpoint":
				if len(ops) != 2 || ops[0].Status != "failed" || ops[1].ArtifactRef != ref || ops[0].ResultSeq <= ops[1].ResultSeq {
					t.Fatal(ops)
				}
				if stop == "checkpoint" {
					facts := state.Checkpoint.Facts
					if len(facts) != 1 || len(facts[0].Evidence) != 2 || facts[0].Evidence[1].ArtifactRef != ref {
						t.Fatal(facts)
					}
				}
			}
			p := &provider.MockProvider{Responses: []provider.MockResponse{provider.TextResponse("unexpected")}}
			res, err := Run(t.Context(), business.Business{}, Options{WorkDir: dir, SessionID: "s", Model: "m", Provider: p, Prompt: "retry"})
			if !errors.Is(err, ErrRecoveryRequired) || res != nil || len(p.Calls) != 0 {
				t.Fatal("interrupted run reached model", err)
			}
			if (stop == "settled" || stop == "checkpoint") && !ops[0].EffectUnknown {
				t.Fatal("legacy failure must not imply rollback", ops)
			}
		})
	}
}

func TestInterruptedConfirmedWriteIsNotReplayed(t *testing.T) {
	dir := t.TempDir()
	s := recoverySession(t, dir)
	mustRecord(t, s.AppendAssistantMessage(schema.Message{ToolCalls: []schema.ToolCall{{ID: "write", Name: "write_file"}}}, session.PhaseAction))
	mustRecord(t, s.AppendToolResult(schema.ToolResult{ToolCallID: "write", Output: "saved"}, "write_file", 1))
	mustRecord(t, s.CheckpointTurn(1, session.ReasonContinue))
	// Crash after the successful receipt, with no pending or failed calls and no session/end.
	mustRecord(t, s.Close())
	state, err := InspectLocalTask(dir, "s", nil, nil)
	mustRecord(t, err)
	if !state.NeedsReview() || len(state.Operations) != 1 || state.Operations[0].Status != "success" || state.Checkpoint == nil || len(state.Checkpoint.Facts) != 1 {
		t.Fatalf("missing confirmed operation: %+v", state)
	}
	facts := state.Checkpoint.Facts
	if len(facts[0].Evidence) != 1 || facts[0].Evidence[0].EventSeq != state.Operations[0].ResultSeq {
		t.Fatalf("wrong receipt evidence: %+v", facts)
	}
	p := &toolProvider{tool: "write_file", args: `{"path":"replayed.txt","content":"unexpected"}`}
	b := writeFileBusiness()
	b.Policy = policy.AllowAll
	res, err := Run(t.Context(), b, Options{WorkDir: dir, SessionID: "s", Model: "m", Provider: p, Prompt: "retry"})
	if !errors.Is(err, ErrRecoveryRequired) || res != nil || p.calls != 0 {
		t.Fatalf("interrupted write reached model: %v, %d calls", err, p.calls)
	}
	if _, err := os.Stat(filepath.Join(dir, "replayed.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected repeated write: %v", err)
	}
}

func TestInspectLocalTaskRechecksOutOfOrderSkillDependencies(t *testing.T) {
	dir := t.TempDir()
	for name, deps := range map[string]string{"dep": "tools: [read_file]", "root": "skills: [workspace:dep]"} {
		folder := filepath.Join(dir, ".claw", "skills", name)
		mustRecord(t, os.MkdirAll(folder, 0700))
		raw := "---\nschema_version: 1\nname: " + name + "\nversion: 1.0.0\ndescription: fixture\nrequires: {" + deps + "}\n---\nbody"
		mustRecord(t, os.WriteFile(filepath.Join(folder, "SKILL.md"), []byte(raw), 0600))
	}
	catalog := testCatalog(t, dir)
	available := func(name string) bool { return name == "read_file" || name == "load_skill" }
	run := skills.NewRun(catalog, available)
	dep, err := run.Activate("workspace:dep", skills.Model)
	mustRecord(t, err)
	root, err := run.Activate("workspace:root", skills.Model)
	mustRecord(t, err)
	s := recoverySession(t, dir)
	mustRecord(t, s.AppendAssistantMessage(schema.Message{ToolCalls: []schema.ToolCall{
		{ID: "d", Name: "load_skill"}, {ID: "r", Name: "load_skill"},
	}}, session.PhaseAction))
	mustRecord(t, s.AppendToolResult(schema.ToolResult{ToolCallID: "r", Skills: root.Bindings}, "load_skill", 1))
	if _, err := InspectLocalTask(dir, "s", catalog, available); err == nil {
		t.Fatal("dependency without historical binding was accepted")
	}
	mustRecord(t, s.AppendToolResult(schema.ToolResult{ToolCallID: "d", Skills: dep.Bindings}, "load_skill", 1))
	mustRecord(t, s.Close())
	state, err := InspectLocalTask(dir, "s", catalog, available)
	if err != nil || len(state.Skills) != 2 {
		t.Fatal(state, err)
	}
	hidden := catalog.View(func(id string) bool { return id != "workspace:dep" })
	if _, err := InspectLocalTask(dir, "s", hidden, available); err == nil {
		t.Fatal("revoked dependency")
	}
	if _, err := InspectLocalTask(dir, "s", catalog, func(name string) bool { return name == "load_skill" }); err == nil {
		t.Fatal("revoked tool")
	}
}
