package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

// LoadSkillTool 让模型按名称主动加载技能正文。
// 比 read_file 读原始文件更安全：路径固定在 .claw/skills/<name>/SKILL.md，
// 模型无法用它读任意文件，输出只含技能正文（frontmatter 已剥除）。
type LoadSkillTool struct {
	workDir string
}

func NewLoadSkillTool(workDir string) *LoadSkillTool {
	return &LoadSkillTool{workDir: workDir}
}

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
		Description: "按名称加载专业技能的正文。名称来自技能清单（系统提示中列出）。返回技能的完整指令正文，加载后应严格照它执行。",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name": map[string]interface{}{
					"type":        "string",
					"description": "技能名称，如 nginx、deploy。与 .claw/skills/<name>/ 目录名一致。",
				},
			},
			"required": []string{"name"},
		},
	}
}

type loadSkillArgs struct {
	Name string `json:"name"`
}

func (t *LoadSkillTool) Execute(_ context.Context, args json.RawMessage) (string, error) {
	var input loadSkillArgs
	if err := json.Unmarshal(args, &input); err != nil {
		return "", errkind.Wrap(errkind.InvalidArgs, fmt.Errorf("参数解析失败: %w", err))
	}
	name := strings.TrimSpace(input.Name)
	if name == "" {
		return "", errkind.Errorf(errkind.InvalidArgs, "name 不能为空")
	}
	// 拒绝路径分隔符和特殊字符，name 必须是一段简单标识符。
	if strings.ContainsAny(name, "/\\.") {
		return "", errkind.Errorf(errkind.InvalidArgs, "name 不合法：不能包含路径分隔符或 ..")
	}

	skillPath := filepath.Join(t.workDir, ".claw", "skills", name, "SKILL.md")
	raw, err := os.ReadFile(skillPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", errkind.Errorf(errkind.NotFound, "技能 %q 不存在", name)
		}
		return "", errkind.Wrap(errkind.Internal, err)
	}

	body := extractSkillBody(string(raw))
	if body == "" {
		return "", errkind.Errorf(errkind.NotFound, "技能 %q 正文为空", name)
	}
	return body, nil
}

// extractSkillBody 从 SKILL.md 内容中剥离 frontmatter，返回正文。
// 若无 frontmatter，返回原始内容。避免导入 internal/context 以防循环依赖。
func extractSkillBody(content string) string {
	if !strings.HasPrefix(content, "---\n") && !strings.HasPrefix(content, "---\r\n") {
		return strings.TrimSpace(content)
	}
	parts := strings.SplitN(content, "---", 3)
	if len(parts) == 3 {
		return strings.TrimSpace(parts[2])
	}
	return strings.TrimSpace(content)
}
