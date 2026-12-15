package context

import (
	"strings"

	"github.com/caogenwang/go-tiny-claw/internal/skills"
)

// Workspace-only compatibility helpers. Runtime assembly passes one catalog per run.
type Skill = skills.Entry
type SkillLoader struct{ catalog *skills.Registry }

func NewSkillLoader(workDir string) *SkillLoader {
	catalog, _, err := skills.Build(skills.Workspace(workDir))
	if err != nil {
		catalog = &skills.Registry{}
	}
	return &SkillLoader{catalog}
}

func (s *SkillLoader) List() string { return skills.NewRun(s.catalog, nil).Index() }

func (s *SkillLoader) Load(name string) (*Skill, error) {
	e, err := s.catalog.Lookup(name)
	if err != nil {
		return nil, err
	}
	return &e, nil
}

func (s *SkillLoader) LoadAll() []*Skill {
	var all []*Skill
	for _, id := range s.catalog.IDs() {
		e, _ := s.Load(id)
		all = append(all, e)
	}
	return all
}

func ResolveSkillFromPrompt(prompt, workDir string) (string, string, error) {
	if !strings.HasPrefix(strings.TrimSpace(prompt), "/") {
		return "", prompt, nil
	}
	l, rest, err := skills.NewRun(NewSkillLoader(workDir).catalog, nil).Resolve(prompt)
	return l.Body, rest, err
}

func AutoResolveSkill(prompt, workDir string) *Skill {
	s := NewSkillLoader(workDir)
	id := s.catalog.Match(prompt)
	if id == "" {
		return nil
	}
	load, err := skills.NewRun(s.catalog, nil).Activate(id, skills.Automatic)
	if err != nil {
		return nil
	}
	e, _ := s.Load(id)
	e.Body = load.Body
	return e
}
