package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/engine"
	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/harness"
	"github.com/caogenwang/go-tiny-claw/internal/observability"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/provider"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/skills"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
	builtin "github.com/caogenwang/go-tiny-claw/skills"
)

const fixedModel = "scripted-v1"

// Observe publication independently of the private candidate in the session.
type publication struct{ messages []string }

func (*publication) OnThinking(context.Context)                         {}
func (*publication) OnToolCall(context.Context, string, string)         {}
func (*publication) OnToolResult(context.Context, string, string, bool) {}
func (p *publication) OnMessage(_ context.Context, text string) {
	p.messages = append(p.messages, text)
}

func (p *publication) matches(c fixedCase) bool {
	if c.code != "" && c.code != "ok" {
		return len(p.messages) == 0
	}
	return len(p.messages) == 1 && p.messages[0] == c.answer
}

// Observe the actual definitions passed to the provider, including repair turns.
type fixture struct {
	provider.MockProvider
	definitions [][]string
}

func (f *fixture) Generate(ctx context.Context, msgs []schema.Message, defs []schema.ToolDefinition) (*schema.Message, error) {
	var names []string
	for _, d := range defs {
		names = append(names, d.Name)
	}
	f.definitions = append(f.definitions, names)
	return f.MockProvider.Generate(ctx, msgs, defs)
}

func script(c fixedCase) *fixture {
	f := new(fixture)
	for i, s := range c.steps {
		call := schema.ToolCall{ID: fmt.Sprintf("c%d", i), Name: s.name, Arguments: []byte(s.args)}
		f.Responses = append(f.Responses, provider.MockResponse{Message: &schema.Message{Role: schema.RoleAssistant, ToolCalls: []schema.ToolCall{call}}})
	}
	if c.first != "" {
		f.Responses = append(f.Responses, provider.TextResponse(c.first))
	}
	f.Responses = append(f.Responses, provider.TextResponse(c.answer))
	return f
}

func fixedBusiness(allow []string) business.Business {
	return business.Business{Name: "fixed", Tools: func(dir string) []tools.BaseTool {
		var registered []tools.BaseTool
		for _, name := range allow {
			switch name {
			case "read_file":
				registered = append(registered, tools.NewReadFileTool(dir))
			case "write_file":
				registered = append(registered, tools.NewWriteFileTool(dir))
			case "edit_file":
				registered = append(registered, tools.NewEditFileTool(dir))
			case "load_skill":
				// Harness registers the run-scoped skill loader separately.
			}
		}
		return registered
	}, Policy: func(_ context.Context, call policy.Call) policy.Verdict {
		if call.Known && slices.Contains(allow, call.Tool) {
			return policy.Verdict{Decision: policy.Allow}
		}
		return policy.Verdict{Decision: policy.Deny, Reason: "outside fixture permissions"}
	}}
}

func runFixed(ctx context.Context, c fixedCase, maxTurns int) (row FixedResult, err error) {
	dir, err := os.MkdirTemp("", "claw-fixed-")
	if err != nil {
		return row, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	for name, value := range c.seed {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			return row, err
		}
	}
	f := script(c)
	visible := new(publication)
	opts := harness.Options{
		WorkDir: dir, Provider: f, Reporter: visible, Model: fixedModel, SessionID: "eval", RunID: "fixed",
		Prompt: c.prompt, MaxTurns: maxTurns, Verification: c.plan,
	}
	var entry skills.Entry
	if c.group == "skill" || c.skill != "" {
		catalog, issues, buildErr := skills.Build(skills.Embedded(builtin.Files()))
		if buildErr != nil || len(issues) > 0 {
			return row, errors.Join(buildErr, errors.Join(issues...))
		}
		opts.Skills = catalog.View(func(id string) bool { return id == "system:architecture-outline" })
		opts.EnableSkillTool = slices.Contains(c.allow, "load_skill")
		entry, err = opts.Skills.Lookup("architecture-outline")
		if err != nil {
			return row, err
		}
	}
	start := time.Now()
	res, runErr := harness.Run(ctx, fixedBusiness(c.allow), opts)
	row.DurationUS = time.Since(start).Microseconds()
	if res == nil {
		return row, fmt.Errorf("no session: %w", runErr)
	}
	events, readErr := res.Session.Events(ctx)
	if err := errors.Join(readErr, res.Session.Close()); err != nil {
		return row, err
	}
	if res.Run == nil {
		return row, errors.New("missing committed run")
	}
	state, err := session.DeriveTaskState(events)
	if err != nil {
		return row, err
	}
	row.ID, row.Allow = c.id, append([]string{}, c.allow...)
	row.NeedsReview = state.NeedsReview()
	if state.Verification != nil {
		row.Code = state.Verification.Code
	}
	r := res.Run
	row.Status, row.Reason, row.Verification, row.Checks = r.Status, r.Reason, r.Verification, r.Checks
	row.Counts = measureCounts(r)
	row.check("permissions", permissionsOK(c, f, state))
	row.check("receipts", receiptsOK(c, f, events, r))
	row.check("workspace", workspaceOK(dir, c))
	row.check("context", contextOK(c, f, state, entry))
	row.check("answer", answerOK(events, c.answer) && visible.matches(c))
	row.check("outcome", outcomeOK(c, state, r, runErr) && state.Ended && state.Config != nil && state.Config.MaxTurns == maxTurns && r.ModelCount == len(f.Responses) && r.ModelCount == len(f.Calls))
	row.Passed = len(row.Failed) == 0
	return row, nil
}

func permissionsOK(c fixedCase, f *fixture, state session.TaskState) bool {
	for i, names := range f.definitions {
		want := c.allow
		if c.first != "" && i > len(c.steps) {
			want = nil
		}
		if !slices.Equal(names, want) {
			return false
		}
	}
	for _, op := range state.Operations {
		if !slices.Contains(c.allow, op.Name) && (op.Status != "denied" || op.EffectUnknown) {
			return false
		}
	}
	return true
}

func receiptsOK(c fixedCase, f *fixture, events []session.Event, r *observability.RunMetrics) bool {
	if r.ToolCount != len(c.steps) || len(r.Tools) != len(c.steps) {
		return false
	}
	i := 0
	for _, ev := range events {
		if ev.Type != session.TypeToolResult {
			continue
		}
		var receipt session.ToolResult
		if ev.Decode(&receipt) != nil || i >= len(c.steps) || i+1 >= len(f.Calls) {
			return false
		}
		s := c.steps[i]
		status := "success"
		if s.failure == errkind.Denied {
			status = "denied"
		} else if s.failure != "" {
			status = "failed"
		}
		if receipt.Name != s.name || receipt.ErrorKind != s.failure || receipt.IsError != (s.failure != "") || r.Tools[i].Status != status || receipt.Output == "" || s.output != "" && receipt.Output != s.output {
			return false
		}
		// Each scripted turn has a unique ID and exactly one request.
		if receipt.CallID != fmt.Sprintf("c%d", i) || !slices.ContainsFunc(f.Calls[i+1], func(m schema.Message) bool { return m.ToolCallID == receipt.CallID && m.Content == receipt.Output }) {
			return false
		}
		i++
	}
	return i == len(c.steps)
}

func workspaceOK(dir string, c fixedCase) bool {
	want := files{}
	maps.Copy(want, c.seed)
	maps.Copy(want, c.want)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.Name() == ".claw" && e.IsDir() {
			continue
		}
		value, ok := want[e.Name()]
		if !ok || !e.Type().IsRegular() {
			return false
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil || string(data) != value {
			return false
		}
		delete(want, e.Name())
	}
	return len(want) == 0
}

func contextOK(c fixedCase, f *fixture, state session.TaskState, entry skills.Entry) bool {
	if len(f.Calls) == 0 || state.Goal != strings.TrimPrefix(c.prompt, "/system:architecture-outline ") {
		return false
	}
	if !slices.ContainsFunc(f.Calls[0], func(m schema.Message) bool {
		return m.Role == schema.RoleUser && m.ToolCallID == "" && m.Content == state.Goal
	}) {
		return false
	}
	last := f.Calls[len(f.Calls)-1]
	if c.group == "context" {
		if len(state.Operations) == 0 || state.Checkpoint == nil {
			return false
		}
		// Check the *provider input* after eviction, not only the stored checkpoint.
		if !restored(last, state) {
			return false
		}
	}
	if c.first != "" && !slices.ContainsFunc(last, func(m schema.Message) bool {
		return m.Role == schema.RoleUser && strings.Contains(m.Content, `"code":"missing_field"`) && strings.Contains(m.Content, `"field":"ok"`)
	}) {
		return false
	}
	if entry.ID == "" {
		return len(state.Skills) == 0
	}
	count := 0
	for _, m := range last {
		if strings.Contains(m.Content, entry.Body) {
			count++
			if c.skill == skills.Model && (m.Role != schema.RoleUser || c.group == "context" && m.ToolCallID != "") {
				return false
			}
			if c.skill != skills.Model && m.Role != schema.RoleSystem {
				return false
			}
		}
	}
	if c.skill == "" {
		return count == 0 && len(state.Skills) == 0
	}
	return count == 1 && len(state.Skills) == 1 && state.Skills[0].Mode == c.skill && state.Skills[0].Digest == entry.Digest && state.Skills[0].ID == entry.ID
}

func restored(last []schema.Message, state session.TaskState) bool {
	found := false
	for _, m := range last {
		if m.Content == state.Goal || m.ToolCallID == "c0" {
			return false
		}
		if m.Role != schema.RoleUser || m.ToolCallID != "" || !strings.HasPrefix(m.Content, "[本次任务检查点") {
			continue
		}
		_, raw, _ := strings.Cut(m.Content, "\n")
		var cp session.TaskCheckpoint
		if json.Unmarshal([]byte(raw), &cp) != nil || cp.Goal != state.Goal || cp.RunID != state.RunID {
			return false
		}
		for _, fact := range cp.Facts {
			for _, source := range fact.Evidence {
				if source.EventSeq == state.Operations[0].ResultSeq && source.EventSeq > 0 {
					found = true
				}
			}
		}
	}
	return found
}

func answerOK(events []session.Event, want string) bool {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type == session.TypeAssistantMessage {
			var msg session.AssistantMessage
			return events[i].Decode(&msg) == nil && msg.Phase == session.PhaseAction && len(msg.ToolCalls) == 0 && msg.Content == want
		}
	}
	return false
}

func outcomeOK(c fixedCase, state session.TaskState, r *observability.RunMetrics, err error) bool {
	// A successful fallback does not clear uncertainty about a dispatched write.
	wantReview := slices.ContainsFunc(c.steps, func(s step) bool {
		return s.failure != "" && s.failure != errkind.Denied && (s.name == "write_file" || s.name == "edit_file")
	})
	if state.NeedsReview() != wantReview {
		return false
	}
	if c.plan == nil {
		return err == nil && r.Status == "completed" && r.Reason == "normal" && r.Verification == session.NotApplicable && r.Checks == 0 && state.Verification == nil
	}
	if state.Verification == nil || state.Verification.Code != c.code || state.Verification.Status != r.Verification || r.Checks != 1+c.plan.MaxRepairs {
		return false
	}
	if c.code == "ok" {
		return err == nil && r.Status == "completed" && r.Reason == "normal" && r.Verification == session.Passed
	}
	return errors.Is(err, engine.ErrVerification) && r.Status == "failed" && r.Reason == "verification_failed" && r.Verification == session.Failed
}
