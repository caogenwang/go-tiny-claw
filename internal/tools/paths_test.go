package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveInWorkDir(t *testing.T) {
	root := t.TempDir()

	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hi"), 0644); err != nil {
		t.Fatalf("准备测试文件失败: %v", err)
	}
	// 指向工作区外的符号链接：任何经由它的访问都必须被拒绝
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatalf("创建符号链接失败: %v", err)
	}

	cases := []struct {
		name    string
		path    string
		wantErr bool
	}{
		{"普通相对路径", "a.txt", false},
		{"目标尚不存在的嵌套路径", "deep/nested/file.go", false},
		{"当前目录", ".", false},
		{"单级越界", "../x", true},
		{"多级越界", "../../etc/passwd", true},
		{"越界后再折返", "sub/../../x", true},
		{"绝对路径", "/etc/passwd", true},
		{"经由符号链接逃逸", "escape/secret.txt", true},
		{"空路径", "", true},
		{"只有空白", "   ", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveInWorkDir(root, tc.path)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("期望被拒绝，实际放行到 %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("期望放行，实际报错: %v", err)
			}

			// 放行的路径必须真的落在工作区内
			rel, relErr := filepath.Rel(root, got)
			if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				t.Fatalf("解析结果越出工作区: %q", got)
			}
		})
	}
}
