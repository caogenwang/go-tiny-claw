package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/skills"
)

// LoadSkillTool uses a run snapshot, never a model-provided path.
type LoadSkillTool struct{ run *skills.Run }

func NewLoadSkillTool(workDir string) *LoadSkillTool {
	catalog, _, err := skills.Build(skills.Workspace(workDir))
	if err != nil {
		catalog = &skills.Registry{}
	}
	return NewRunSkillTool(skills.NewRun(catalog, nil))
}

func NewRunSkillTool(run *skills.Run) *LoadSkillTool { return &LoadSkillTool{run} }

func (t *LoadSkillTool) Name() string { return "load_skill" }

func (t *LoadSkillTool) Spec() ToolSpec { return ToolSpec{SideEffect: false} }

func (t *LoadSkillTool) Meta() schema.ToolMeta {
	return schema.ToolMeta{
		SideEffect: schema.SideEffectRead,
		Timeout:    5 * time.Second,
		Idempotent: true,
	}
}

func (t *LoadSkillTool) Definition() schema.ToolDefinition {
	return schema.ToolDefinition{
		Name:        t.Name(),
		Description: "按名称加载专业技能的正文。名称来自技能清单（系统提示中列出）。首次加载返回完整正文，重复加载不重复注入。",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name": map[string]interface{}{
					"type":        "string",
					"description": "优先使用索引中的限定名称，如 system:example。",
				},
			},
			"required": []string{"name"},
		},
	}
}

type loadSkillArgs struct {
	Name string `json:"name"`
}

func (t *LoadSkillTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	load, err := t.load(ctx, args)
	return load.Body, err
}

func (t *LoadSkillTool) load(ctx context.Context, args json.RawMessage) (skills.Load, error) {
	if err := ctx.Err(); err != nil {
		return skills.Load{}, errkind.Wrap(errkind.Canceled, err)
	}
	var input loadSkillArgs
	if err := json.Unmarshal(args, &input); err != nil {
		return skills.Load{}, errkind.Wrap(errkind.InvalidArgs, fmt.Errorf("参数解析失败: %w", err))
	}
	load, err := t.run.Activate(strings.TrimSpace(input.Name), skills.Model)
	if err != nil {
		kind := errkind.Denied
		switch {
		case errors.Is(err, skills.ErrMissing):
			kind = errkind.NotFound
		case errors.Is(err, skills.ErrManifest):
			kind = errkind.InvalidArgs
		case errors.Is(err, skills.ErrAmbiguous):
			kind = errkind.Conflict
		}
		return skills.Load{}, errkind.Wrap(kind, err)
	}
	if len(load.Bindings) == 0 {
		load.Body = "技能已在本次任务中加载。"
	}
	return load, nil
}
