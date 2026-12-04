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

// 斜杠命令识别：/skill-name 实际任务 → (skillBody, "实际任务", nil)
func TestResolveSkillFromPrompt(t *testing.T) {
	dir := t.TempDir()
	skillDir := filepath.Join(dir, ".claw", "skills", "nginx")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "---\nname: nginx\ndescription: nginx 排障\n---\n\n你是 nginx 专家。先看 error.log。"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name     string
		prompt   string
		wantBody string
		wantRest string
		wantErr  bool
	}{
		{
			name:     "无斜杠",
			prompt:   "修复 bug",
			wantBody: "",
			wantRest: "修复 bug",
		},
		{
			name:     "激活 nginx 技能",
			prompt:   "/nginx 检查 5xx",
			wantBody: "你是 nginx 专家。先看 error.log。",
			wantRest: "检查 5xx",
		},
		{
			name:     "纯技能名无任务",
			prompt:   "/nginx",
			wantBody: "你是 nginx 专家。先看 error.log。",
			wantRest: "",
		},
		{
			name:     "技能不存在",
			prompt:   "/unknown 任务",
			wantBody: "",
			wantRest: "/unknown 任务",
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, rest, err := ResolveSkillFromPrompt(tt.prompt, dir)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr {
				if body != tt.wantBody {
					t.Errorf("body = %q, want %q", body, tt.wantBody)
				}
				if rest != tt.wantRest {
					t.Errorf("rest = %q, want %q", rest, tt.wantRest)
				}
			}
		})
	}
}
