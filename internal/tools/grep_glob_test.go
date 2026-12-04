package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// grepGlobFixture 建一个带 Go 源码的临时工作区。
func grepGlobFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"main.go":         "package main\n\nfunc main() {}\n",
		"util/util.go":    "package util\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n",
		"util/util_test.go": "package util\n\nfunc TestAdd(t *testing.T) {\n\tif Add(1, 2) != 3 {\n\t\tt.Fail()\n\t}\n}\n",
		"docs/readme.md":   "# 标题\n\n正文包含 Add 关键字。\n",
	}
	for rel, content := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// 隐藏目录应被跳过
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, ".git", "config"), []byte("Add\n"), 0o644)
	return dir
}

func mustJSON(t *testing.T, v map[string]interface{}) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// 1. 基本搜索：命中返回 file:line: 格式
func TestGrepBasic(t *testing.T) {
	dir := grepGlobFixture(t)
	tool := NewGrepTool(dir)
	out, err := tool.Execute(context.Background(), mustJSON(t, map[string]interface{}{"pattern": "func Add"}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "util/util.go:3: func Add(a, b int) int {") {
		t.Fatalf("未命中 util.go:3: %q", out)
	}
	// .git 里的内容不应出现
	if strings.Contains(out, ".git") {
		t.Fatalf("隐藏目录不应被搜索: %q", out)
	}
}

// 2. include 过滤 + 大小写
func TestGrepIncludeAndCase(t *testing.T) {
	dir := grepGlobFixture(t)
	tool := NewGrepTool(dir)

	out, err := tool.Execute(context.Background(), mustJSON(t, map[string]interface{}{
		"pattern": "add", "include": "*.go", "ignore_case": true,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "util/util.go:3: func Add") {
		t.Fatalf("忽略大小写未命中: %q", out)
	}
	// markdown 里的 Add 不应出现（include 只留 *.go）
	if strings.Contains(out, "readme.md") {
		t.Fatalf("include 过滤失效: %q", out)
	}

	// 不忽略大小写时 add 不命中 Add
	out2, err := tool.Execute(context.Background(), mustJSON(t, map[string]interface{}{"pattern": "add"}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out2, "func Add") {
		t.Fatalf("默认应区分大小写: %q", out2)
	}
}

// 3. 无效正则报 invalid_args
func TestGrepBadRegex(t *testing.T) {
	dir := grepGlobFixture(t)
	tool := NewGrepTool(dir)
	_, err := tool.Execute(context.Background(), mustJSON(t, map[string]interface{}{"pattern": "[invalid"}))
	if err == nil || !strings.Contains(err.Error(), "无效正则") {
		t.Fatalf("无效正则应报错: %v", err)
	}
}

// 4. 无结果返回提示
func TestGrepNoMatch(t *testing.T) {
	dir := grepGlobFixture(t)
	tool := NewGrepTool(dir)
	out, err := tool.Execute(context.Background(), mustJSON(t, map[string]interface{}{"pattern": "zzz_nomatch"}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "无匹配") {
		t.Fatalf("无结果应有提示: %q", out)
	}
}

// 5. 限定 path 子目录
func TestGrepScopedPath(t *testing.T) {
	dir := grepGlobFixture(t)
	tool := NewGrepTool(dir)
	out, err := tool.Execute(context.Background(), mustJSON(t, map[string]interface{}{"pattern": "Add", "path": "docs"}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "docs/readme.md:3") {
		t.Fatalf("子目录搜索失败: %q", out)
	}
	if strings.Contains(out, "util.go") {
		t.Fatalf("不应搜索 docs 之外: %q", out)
	}
}

// 6. glob 基本匹配 + ** 递归
func TestGlobBasic(t *testing.T) {
	dir := grepGlobFixture(t)
	tool := NewGlobTool(dir)

	out, err := tool.Execute(context.Background(), mustJSON(t, map[string]interface{}{"pattern": "**/*_test.go"}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "util/util_test.go") {
		t.Fatalf("** 递归未命中: %q", out)
	}
	if strings.Contains(out, "main.go") {
		t.Fatalf("不应匹配非 _test.go: %q", out)
	}
}

// 7. glob 简单模式
func TestGlobSimpleName(t *testing.T) {
	dir := grepGlobFixture(t)
	tool := NewGlobTool(dir)
	out, err := tool.Execute(context.Background(), mustJSON(t, map[string]interface{}{"pattern": "*.go"}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "main.go") {
		t.Fatalf("简单模式未命中 main.go: %q", out)
	}
	// 子目录的 util.go 也算（文件名匹配）
	if !strings.Contains(out, "util/util.go") {
		t.Fatalf("文件名匹配未命中子目录: %q", out)
	}
}

// 8. glob 无结果与空 pattern
func TestGlobEdge(t *testing.T) {
	dir := grepGlobFixture(t)
	tool := NewGlobTool(dir)

	out, err := tool.Execute(context.Background(), mustJSON(t, map[string]interface{}{"pattern": "*.nomatch"}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "无匹配文件") {
		t.Fatalf("无结果应有提示: %q", out)
	}

	if _, err := tool.Execute(context.Background(), mustJSON(t, map[string]interface{}{"pattern": ""})); err == nil {
		t.Fatal("空 pattern 应报错")
	}
}

// 9. glob 隐藏目录跳过
func TestGlobSkipsHidden(t *testing.T) {
	dir := grepGlobFixture(t)
	tool := NewGlobTool(dir)
	out, err := tool.Execute(context.Background(), mustJSON(t, map[string]interface{}{"pattern": "**/*"}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, ".git") {
		t.Fatalf("隐藏目录不应出现: %q", out)
	}
}

// 10. 工具元属性：只读、幂等
func TestGrepGlobMeta(t *testing.T) {
	dir := grepGlobFixture(t)
	for _, tool := range []BaseTool{NewGrepTool(dir), NewGlobTool(dir)} {
		meta := tool.Meta()
		if meta.SideEffect != "read" {
			t.Errorf("%s SideEffect = %v, want read", tool.Name(), meta.SideEffect)
		}
		if !meta.Idempotent {
			t.Errorf("%s 应幂等", tool.Name())
		}
		if meta.Timeout != 10*time.Second {
			t.Errorf("%s Timeout = %v, want 10s", tool.Name(), meta.Timeout)
		}
	}
}
