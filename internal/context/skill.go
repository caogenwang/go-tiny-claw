package context

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

type Skill struct {
	Name        string
	Description string
	// Triggers 是触发自动加载的关键词列表（大小写不敏感）。
	// frontmatter 格式：triggers: nginx, 5xx, error.log
	Triggers []string
	Body     string
}

type SkillLoader struct {
	workDir string
}

func NewSkillLoader(workDir string) *SkillLoader {
	return &SkillLoader{workDir: workDir}
}

// List 返回技能的清单（名字 + 触发条件），不含正文。正文属于按需读取的内容：
// 模型需要时用 read_file 读 `.claw/skills/<name>/SKILL.md`，系统提示只保留索引。
// 把全文常驻进系统提示会随技能数量无限膨胀，且绝大多数技能一次任务都用不到。
func (s *SkillLoader) List() string {
	skillBaseDir := filepath.Join(s.workDir, ".claw", "skills")

	if _, err := os.Stat(skillBaseDir); os.IsNotExist(err) {
		return ""
	}

	var skillsBuilder strings.Builder
	skillsBuilder.WriteString("\n### 可用专业技能 (Agent Skills)\n")
	skillsBuilder.WriteString("以下技能按需加载：先用 read_file 读 `.claw/skills/<技能名>/SKILL.md` 拿到正文，再严格照它执行。\n\n")

	err := filepath.WalkDir(skillBaseDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && d.Name() == "SKILL.md" {
			content, err := os.ReadFile(path)
			if err == nil {
				skill := parseSkillMD(string(content))
				fmt.Fprintf(&skillsBuilder, "- **%s**：%s\n", skill.Name, skill.Description)
			}
		}
		return nil
	})

	if err != nil || skillsBuilder.Len() < 60 {
		return ""
	}

	return skillsBuilder.String()
}

// Load 读取指定技能的完整正文，用于激活时注入系统提示。
// 技能名就是 .claw/skills/<name>/SKILL.md 的目录名。
func (s *SkillLoader) Load(name string) (*Skill, error) {
	skillPath := filepath.Join(s.workDir, ".claw", "skills", name, "SKILL.md")
	content, err := os.ReadFile(skillPath)
	if err != nil {
		return nil, fmt.Errorf("读取技能 %q 失败: %w", name, err)
	}
	skill := parseSkillMD(string(content))
	return &skill, nil
}

// ResolveSkillFromPrompt 检测以 /skill-name 开头的斜杠命令。
// 检测到时，加载对应技能正文，返回 (skillBody, 剩余任务, nil)；
// 无斜杠前缀时，返回 ("", 原始 prompt, nil)；
// 技能不存在时，返回错误——调用方通常应降级为无技能运行而不是中止。
func ResolveSkillFromPrompt(prompt, workDir string) (skillBody, actualPrompt string, err error) {
	p := strings.TrimSpace(prompt)
	if !strings.HasPrefix(p, "/") {
		return "", prompt, nil
	}
	// 取斜杠后第一段（空白前）作为技能名。
	tail := p[1:]
	end := strings.IndexAny(tail, " \t\n")
	var name, rest string
	if end < 0 {
		name = tail
		rest = ""
	} else {
		name = tail[:end]
		rest = strings.TrimSpace(tail[end+1:])
	}
	sk, loadErr := NewSkillLoader(workDir).Load(name)
	if loadErr != nil {
		return "", prompt, loadErr
	}
	return sk.Body, rest, nil
}

// LoadAll 读取 .claw/skills/ 下所有技能（含正文和触发词），供自动匹配使用。
func (s *SkillLoader) LoadAll() []*Skill {
	skillBaseDir := filepath.Join(s.workDir, ".claw", "skills")
	var skills []*Skill
	_ = filepath.WalkDir(skillBaseDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != "SKILL.md" {
			return nil
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		sk := parseSkillMD(string(content))
		skills = append(skills, &sk)
		return nil
	})
	return skills
}

// AutoResolveSkill 扫描所有技能的触发词，返回第一个命中的技能。
// 匹配规则：prompt 中包含任意一个触发词（大小写不敏感）即算命中。
// 未命中时返回 nil。
func AutoResolveSkill(prompt, workDir string) *Skill {
	lower := strings.ToLower(prompt)
	for _, sk := range NewSkillLoader(workDir).LoadAll() {
		for _, kw := range sk.Triggers {
			if strings.Contains(lower, strings.ToLower(strings.TrimSpace(kw))) {
				return sk
			}
		}
	}
	return nil
}

func parseSkillMD(content string) Skill {
	skill := Skill{
		Name:        "Unknown Skill",
		Description: "No description provided.",
		Body:        content,
	}

	if strings.HasPrefix(content, "---\n") || strings.HasPrefix(content, "---\r\n") {
		parts := strings.SplitN(content, "---", 3)
		if len(parts) == 3 {
			frontmatter := parts[1]
			skill.Body = strings.TrimSpace(parts[2])

			lines := strings.Split(frontmatter, "\n")
			for _, line := range lines {
				line = strings.TrimSpace(line)
				switch {
				case strings.HasPrefix(line, "name:"):
					skill.Name = strings.TrimSpace(strings.TrimPrefix(line, "name:"))
				case strings.HasPrefix(line, "description:"):
					skill.Description = strings.TrimSpace(strings.TrimPrefix(line, "description:"))
				case strings.HasPrefix(line, "triggers:"):
					raw := strings.TrimSpace(strings.TrimPrefix(line, "triggers:"))
					for _, kw := range strings.Split(raw, ",") {
						kw = strings.TrimSpace(kw)
						if kw != "" {
							skill.Triggers = append(skill.Triggers, kw)
						}
					}
				}
			}
		}
	}

	return skill
}
