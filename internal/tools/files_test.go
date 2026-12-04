package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

func TestWriteFileIfExistsFail(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()

	// 先创建文件
	_, err := NewWriteFileTool(root).Execute(ctx, []byte(`{"path":"exist.txt","content":"original"}`))
	if err != nil {
		t.Fatalf("准备文件失败: %v", err)
	}

	// if_exists=fail 应拒绝覆盖
	_, err = NewWriteFileTool(root).Execute(ctx, []byte(`{"path":"exist.txt","content":"new","if_exists":"fail"}`))
	if err == nil {
		t.Fatal("if_exists=fail 时文件已存在必须返回错误")
	}

	// 确认原文件未被修改
	raw, _ := os.ReadFile(filepath.Join(root, "exist.txt"))
	if string(raw) != "original" {
		t.Fatalf("文件被意外修改: %q", raw)
	}

	// if_exists=overwrite 应允许覆盖
	_, err = NewWriteFileTool(root).Execute(ctx, []byte(`{"path":"exist.txt","content":"overwritten","if_exists":"overwrite"}`))
	if err != nil {
		t.Fatalf("if_exists=overwrite 应允许覆盖: %v", err)
	}

	raw, _ = os.ReadFile(filepath.Join(root, "exist.txt"))
	if string(raw) != "overwritten" {
		t.Fatalf("覆盖失败: %q", raw)
	}
}

func TestEditFileWithSHA256Check(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()

	// 准备文件
	content := "line1\nline2\nline3"
	writeArgs, _ := json.Marshal(map[string]string{"path": "test.txt", "content": content})
	_, err := NewWriteFileTool(root).Execute(ctx, writeArgs)
	if err != nil {
		t.Fatalf("准备文件失败: %v", err)
	}

	// 计算正确的 SHA-256
	correctHash := sha256.Sum256([]byte(content))
	correctHex := hex.EncodeToString(correctHash[:])

	// 用正确的哈希值修改应成功
	editArgs1, _ := json.Marshal(map[string]string{
		"path":            "test.txt",
		"old_text":        "line2",
		"new_text":        "LINE2",
		"expected_sha256": correctHex,
	})
	_, err = NewEditFileTool(root).Execute(ctx, editArgs1)
	if err != nil {
		t.Fatalf("正确哈希值应允许修改: %v", err)
	}

	// 再次修改，用旧哈希值应失败
	editArgs2, _ := json.Marshal(map[string]string{
		"path":            "test.txt",
		"old_text":        "LINE2",
		"new_text":        "line2",
		"expected_sha256": correctHex,
	})
	_, err = NewEditFileTool(root).Execute(ctx, editArgs2)
	if err == nil {
		t.Fatal("旧哈希值应被拒绝，防止覆盖中间修改")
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
