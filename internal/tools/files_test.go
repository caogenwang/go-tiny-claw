package tools

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// 三个文件工具都必须走同一个路径校验：模型给出的路径是外部输入。
func TestFileToolsRejectEscape(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()

	tools := []struct {
		name string
		exec func(args string) error
	}{
		{"read_file", func(args string) error {
			_, err := NewReadFileTool(root).Execute(ctx, []byte(args))
			return err
		}},
		{"write_file", func(args string) error {
			_, err := NewWriteFileTool(root).Execute(ctx, []byte(args))
			return err
		}},
		{"edit_file", func(args string) error {
			_, err := NewEditFileTool(root).Execute(ctx, []byte(args))
			return err
		}},
	}

	cases := map[string]string{
		"多级越界": `{"path":"../../etc/passwd","content":"x","old_text":"a","new_text":"b"}`,
		"单级越界": `{"path":"../outside.txt","content":"x","old_text":"a","new_text":"b"}`,
		"绝对路径": `{"path":"/etc/passwd","content":"x","old_text":"a","new_text":"b"}`,
	}

	for _, tool := range tools {
		for caseName, args := range cases {
			t.Run(tool.name+"/"+caseName, func(t *testing.T) {
				if err := tool.exec(args); err == nil {
					t.Fatal("越界路径必须被拒绝")
				}
			})
		}
	}
}

func TestWriteFileCreatesNestedDirs(t *testing.T) {
	root := t.TempDir()

	_, err := NewWriteFileTool(root).Execute(context.Background(),
		[]byte(`{"path":"a/b/c.txt","content":"hello"}`))
	if err != nil {
		t.Fatalf("写入嵌套路径失败: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(root, "a", "b", "c.txt"))
	if err != nil {
		t.Fatalf("文件未写入预期位置: %v", err)
	}
	if string(raw) != "hello" {
		t.Fatalf("内容不符: %q", raw)
	}
}

func TestReadFileRoundTrip(t *testing.T) {
	root := t.TempDir()

	if _, err := NewWriteFileTool(root).Execute(context.Background(),
		[]byte(`{"path":"note.md","content":"第一行\n第二行"}`)); err != nil {
		t.Fatalf("准备文件失败: %v", err)
	}

	out, err := NewReadFileTool(root).Execute(context.Background(), []byte(`{"path":"note.md"}`))
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if out != "第一行\n第二行" {
		t.Fatalf("内容不符: %q", out)
	}
}

// 行号区间让大文件可以先 grep 定位再读区间，而不是整读触发落盘。
func TestReadFileLineRange(t *testing.T) {
	root := t.TempDir()
	if _, err := NewWriteFileTool(root).Execute(context.Background(),
		[]byte(`{"path":"f.txt","content":"line1\nline2\nline3\nline4\n"}`)); err != nil {
		t.Fatalf("准备文件失败: %v", err)
	}

	out, err := NewReadFileTool(root).Execute(context.Background(), []byte(`{"path":"f.txt","start_line":2,"end_line":3}`))
	if err != nil {
		t.Fatalf("读取区间失败: %v", err)
	}
	if out != "line2\nline3" {
		t.Fatalf("区间内容不符: %q", out)
	}

	// 省略 end_line 读到末尾。
	out, err = NewReadFileTool(root).Execute(context.Background(), []byte(`{"path":"f.txt","start_line":3}`))
	if err != nil {
		t.Fatalf("读到末尾失败: %v", err)
	}
	if out != "line3\nline4" {
		t.Fatalf("末尾区间内容不符: %q", out)
	}
}
