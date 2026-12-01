package context

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// List 只列名字与触发条件，正文不进系统提示——否则技能数量一多提示词就无限膨胀。
func TestSkillListOmitsBody(t *testing.T) {
	dir := t.TempDir()
	skillDir := filepath.Join(dir, ".claw", "skills", "deploy")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("创建技能目录: %v", err)
	}
	body := "---\nname: deploy\ndescription: 发布上线\n---\n\n# 发布步骤\n先备份再发布。这是一段很长的正文。"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(body), 0o644); err != nil {
		t.Fatalf("写入 SKILL.md: %v", err)
	}

	got := NewSkillLoader(dir).List()
	if !strings.Contains(got, "deploy") || !strings.Contains(got, "发布上线") {
		t.Fatalf("清单缺名字或触发条件: %q", got)
	}
	if strings.Contains(got, "发布步骤") || strings.Contains(got, "先备份再发布") {
		t.Fatalf("技能正文不应进清单: %q", got)
	}
}
