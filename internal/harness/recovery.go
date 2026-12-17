package harness

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/skills"
)

// InspectLocalTask is a read-only replanning path for a trusted local workspace.
// It has no provider, executor, or writer. A Web caller must not use local file
// authority to bypass the platform's owner, grant and retention checks.
func InspectLocalTask(dir, id string, catalog *skills.Registry, available func(string) bool) (session.TaskState, error) {
	var empty session.TaskState
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, `/\`) {
		return empty, errors.New("无效的会话 ID")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return empty, err
	}
	defer root.Close()
	raw, err := root.ReadFile(filepath.Join(".claw", "sessions", id+".jsonl"))
	if err != nil {
		return empty, err
	}
	events, err := session.DecodeLog(raw)
	if err != nil {
		return empty, err
	}
	var start session.SessionStart
	if len(events) == 0 || events[0].Type != session.TypeSessionStart || events[0].Decode(&start) != nil || start.FormatVersion != session.FormatVersion || start.ID != id || start.WorkDir != dir {
		return empty, errors.New("会话版本、标识或工作区不匹配")
	}
	state, err := session.DeriveTaskState(events)
	if err != nil {
		return empty, err
	}
	if !state.Started {
		return empty, errors.New("会话中没有可检查的任务")
	}
	// Legacy runs have no replayable configuration binding. They are still
	// inspectable so the caller can review operations, but never auto-resumable.
	if state.Config != nil && (state.RunID == "" || state.PromptSeq == 0) {
		return empty, session.ErrCorrupt
	}
	if state.PromptSeq != 0 {
		var prompt session.SystemPrompt
		if events[state.PromptSeq-1].Decode(&prompt) != nil || prompt.Hash != session.Hash(prompt.Content) {
			return empty, session.ErrCorrupt
		}
	}
	if len(state.Skills) == 0 {
		return state, nil
	}
	if catalog == nil {
		return empty, skills.ErrMissing
	}
	// Resolve only against the current authorized view. Never substitute a newer
	// body for a historical binding, or silently grant a newly added dependency.
	// Concurrent load_skill results may be committed in a different order
	// from activation. Compare the whole dependency closure, not each delta.
	historical := make(map[string]skills.Binding)
	for _, b := range state.Skills {
		if _, duplicate := historical[b.ID]; duplicate {
			return empty, session.ErrCorrupt
		}
		if b.Mode == skills.Model && (available == nil || !available("load_skill")) {
			return empty, skills.ErrMissing
		}
		historical[b.ID] = b
	}
	run := skills.NewRun(catalog, available)
	for _, b := range state.Skills {
		load, err := run.Activate(b.ID, b.Mode)
		if err != nil {
			return empty, err
		}
		for _, current := range load.Bindings {
			if historical[current.ID] != current {
				return empty, errors.New("历史技能或依赖版本不匹配")
			}
			delete(historical, current.ID)
		}
	}
	if len(historical) != 0 {
		return empty, skills.ErrMissing
	}
	return state, nil
}
