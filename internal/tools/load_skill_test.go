package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func skillFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	skillDir := filepath.Join(dir, ".claw", "skills", "nginx")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "---\nname: nginx\ndescription: nginx 排障\ntriggers: nginx, 5xx, error.log\n---\n\n先看 error.log 再查 worker。"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// 1. 正常加载：返回剥除 frontmatter 后的正文
func TestLoadSkillBasic(t *testing.T) {
	dir := skillFixture(t)
	tool := NewLoadSkillTool(dir)
	out, err := tool.Execute(context.Background(), []byte(`{"name":"nginx"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "先看 error.log") {
		t.Fatalf("正文缺失: %q", out)
	}
	if strings.Contains(out, "description:") || strings.Contains(out, "triggers:") {
		t.Fatalf("frontmatter 不应出现: %q", out)
	}
}

// 2. 技能不存在报 not_found
func TestLoadSkillNotFound(t *testing.T) {
	dir := skillFixture(t)
	tool := NewLoadSkillTool(dir)
	_, err := tool.Execute(context.Background(), []byte(`{"name":"ghost"}`))
	if err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("应报不存在: %v", err)
	}
}

// 3. 路径注入拒绝：name 含 / 或 . 报 invalid_args
func TestLoadSkillPathInjection(t *testing.T) {
	dir := skillFixture(t)
	tool := NewLoadSkillTool(dir)
	for _, bad := range []string{"../../etc", "a/b", "..", "a.b"} {
		args := []byte(`{"name":"` + bad + `"}`)
		if _, err := tool.Execute(context.Background(), args); err == nil {
			t.Fatalf("name=%q 应被拒绝", bad)
		}
	}
}

// 4. 空参数报错
func TestLoadSkillEmptyArgs(t *testing.T) {
	dir := skillFixture(t)
	tool := NewLoadSkillTool(dir)
	if _, err := tool.Execute(context.Background(), []byte(`{"name":""}`)); err == nil {
		t.Fatal("空 name 应报错")
	}
	if _, err := tool.Execute(context.Background(), []byte(`{}`)); err == nil {
		t.Fatal("缺 name 应报错")
	}
}

// 5. 无 frontmatter 的技能也能加载（返回全文）
func TestLoadSkillNoFrontmatter(t *testing.T) {
	dir := skillFixture(t)
	plainDir := filepath.Join(dir, ".claw", "skills", "plain")
	if err := os.MkdirAll(plainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plainDir, "SKILL.md"), []byte("纯正文技能内容。"), 0o644); err != nil {
		t.Fatal(err)
	}
	tool := NewLoadSkillTool(dir)
	out, err := tool.Execute(context.Background(), []byte(`{"name":"plain"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "纯正文技能内容") {
		t.Fatalf("无 frontmatter 加载失败: %q", out)
	}
}

// 6. 元属性：只读幂等
func TestLoadSkillMeta(t *testing.T) {
	tool := NewLoadSkillTool("/tmp")
	meta := tool.Meta()
	if meta.SideEffect != "read" || !meta.Idempotent {
		t.Fatalf("meta = %+v", meta)
	}
	if tool.Name() != "load_skill" {
		t.Fatal("工具名错误")
	}
}
