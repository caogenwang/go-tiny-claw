package context

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/skills"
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

// TestParseSkillMDTriggers 验证 frontmatter 中的 triggers 字段被正确解析。
func TestParseSkillMDTriggers(t *testing.T) {
	content := "---\nname: nginx\ndescription: nginx 排障\ntriggers: nginx, 5xx, error.log\n---\n\n正文内容。"
	sk, _, err := skills.Parse("nginx", []byte(content))
	if err != nil {
		t.Fatal(err)
	}
	if sk.Name != "nginx" {
		t.Errorf("name = %q, want nginx", sk.Name)
	}
	want := []string{"nginx", "5xx", "error.log"}
	if len(sk.Triggers) != len(want) {
		t.Fatalf("triggers = %v, want %v", sk.Triggers, want)
	}
	for i, kw := range want {
		if sk.Triggers[i] != kw {
			t.Errorf("triggers[%d] = %q, want %q", i, sk.Triggers[i], kw)
		}
	}
}

// TestAutoResolveSkill 验证关键词自动匹配：prompt 包含触发词时返回对应技能，否则返回 nil。
func TestAutoResolveSkill(t *testing.T) {
	dir := t.TempDir()
	skillDir := filepath.Join(dir, ".claw", "skills", "nginx")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "---\nname: nginx\ndescription: nginx 排障\ntriggers: nginx, 5xx\n---\n\nnginx 专家正文。"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		prompt  string
		wantHit bool
	}{
		{"检查 nginx 配置", true},
		{"为什么出现 5xx 错误", true},
		{"大写 NGINX 也能匹配", true},
		{"修复数据库连接", false},
		{"", false},
	}
	for _, tt := range tests {
		sk := AutoResolveSkill(tt.prompt, dir)
		if (sk != nil) != tt.wantHit {
			t.Errorf("prompt=%q: got skill=%v, wantHit=%v", tt.prompt, sk, tt.wantHit)
		}
		if sk != nil && sk.Name != "nginx" {
			t.Errorf("命中了错误的技能: %q", sk.Name)
		}
	}
}

// TestAutoResolveSkillNoDir 验证技能目录不存在时不 panic，返回 nil。
func TestAutoResolveSkillNoDir(t *testing.T) {
	dir := t.TempDir() // 没有 .claw/skills 子目录
	if sk := AutoResolveSkill("nginx 配置", dir); sk != nil {
		t.Errorf("无技能目录时应返回 nil, got %+v", sk)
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
