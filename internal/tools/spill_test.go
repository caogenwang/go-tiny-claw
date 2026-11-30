package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

// 超长输出落盘（阶段 B）：模型永远看不到「被静默截断」的结果，
// 拿到的要么是全文，要么是预览 + 可取回全文的路径。

func TestShortOutputStaysInline(t *testing.T) {
	workDir := t.TempDir()
	got := inlineOutput(workDir, "bash", "hello")

	if got != "hello" {
		t.Fatalf("短输出被改动: %q", got)
	}
	if _, err := os.Stat(filepath.Join(workDir, outputRelDir)); !os.IsNotExist(err) {
		t.Fatalf("短输出不应创建溢写目录，实际: %v", err)
	}
}

func TestOversizedOutputSpillsWithPointer(t *testing.T) {
	workDir := t.TempDir()
	full := strings.Repeat("日志行\n", 4000) // 16000 字节，远超上限

	got := inlineOutput(workDir, "bash", full)

	entries, err := os.ReadDir(filepath.Join(workDir, filepath.FromSlash(outputRelDir)))
	if err != nil || len(entries) != 1 {
		t.Fatalf("溢写文件数量异常: %v, %v", entries, err)
	}
	if !strings.Contains(got, outputRelDir+"/"+entries[0].Name()) {
		t.Fatalf("缺少溢写路径提示:\n%s", got)
	}
	saved, err := os.ReadFile(filepath.Join(workDir, filepath.FromSlash(outputRelDir), entries[0].Name()))
	if err != nil {
		t.Fatalf("溢写文件不可读: %v", err)
	}
	if string(saved) != full {
		t.Fatalf("溢写内容与原始输出不一致：%d 字节 vs %d 字节", len(saved), len(full))
	}
	if len(got) >= len(full) {
		t.Fatalf("回给模型的文本未压缩：%d 字节", len(got))
	}
}

// 截断只能在字符边界上：切开一个中文字符会让模型看到乱码，而且 JSON 编码后长度还会变。
func TestTruncateAtBoundaryKeepsRunes(t *testing.T) {
	if got := truncateAtBoundary("短", 100); got != "短" {
		t.Fatalf("未超限时不应截断: %q", got)
	}

	s := strings.Repeat("中", 100) // 每字 3 字节，300 字节
	got := truncateAtBoundary(s, 100)

	if len(got) > 100 {
		t.Fatalf("截断后长度 %d 超过上限 100", len(got))
	}
	if !utf8.ValidString(got) {
		t.Fatalf("截断切开了字符: %q", got)
	}
	if len(got) == 0 {
		t.Fatal("截断后内容为空")
	}
}

// 落盘失败必须说出来：把它当成正常截断，模型会以为预览就是全文。
func TestSpillFailureIsReported(t *testing.T) {
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, ".claw"), []byte("占位"), 0o644); err != nil {
		t.Fatalf("准备失败: %v", err)
	}

	got := inlineOutput(workDir, "bash", strings.Repeat("x", maxInlineBytes+1))

	if !strings.Contains(got, "全文落盘失败") {
		t.Fatalf("未报告落盘失败:\n%s", got)
	}
}

// 通过 registry 走一遍：工具本身不截断，长度上限由执行层统一施加。
func TestRegistrySpillsOversizedToolOutput(t *testing.T) {
	workDir := t.TempDir()
	full := strings.Repeat("y", maxInlineBytes+500)
	r := NewRegistry(workDir)
	r.Register(&stubTool{name: "bash", output: full})

	res := r.Execute(t.Context(), schema.ToolCall{ID: "c1", Name: "bash", Arguments: json.RawMessage(`{}`)})

	if res.IsError {
		t.Fatalf("不应失败: %s", res.Output)
	}
	if !strings.Contains(res.Output, outputRelDir+"/bash-") {
		t.Fatalf("缺少溢写路径:\n%s", res.Output)
	}
	entries, err := os.ReadDir(filepath.Join(workDir, filepath.FromSlash(outputRelDir)))
	if err != nil || len(entries) != 1 {
		t.Fatalf("溢写文件数量异常: %v, %v", entries, err)
	}
}
