package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"time"
)

func TestBashSuccess(t *testing.T) {
	tool := NewBashTool(t.TempDir())

	out, err := tool.Execute(context.Background(), []byte(`{"command":"echo hello"}`))
	if err != nil {
		t.Fatalf("期望成功，实际报错: %v", err)
	}
	if !strings.Contains(out, "hello") {
		t.Fatalf("输出丢失: %q", out)
	}
}

func TestBashEmptyOutput(t *testing.T) {
	tool := NewBashTool(t.TempDir())

	out, err := tool.Execute(context.Background(), []byte(`{"command":"true"}`))
	if err != nil {
		t.Fatalf("期望成功，实际报错: %v", err)
	}
	if !strings.Contains(out, "无终端输出") {
		t.Fatalf("空输出应有明确提示，实际: %q", out)
	}
}

// 非零退出码必须变成 error，否则 IsError 恒为 false，
// 死循环检测与报错救援对 bash 全部失效。
func TestBashNonZeroExitIsError(t *testing.T) {
	tool := NewBashTool(t.TempDir())

	out, err := tool.Execute(context.Background(), []byte(`{"command":"exit 3"}`))
	if err == nil {
		t.Fatal("非零退出码必须返回 error")
	}
	if !strings.Contains(err.Error(), "退出码 3") {
		t.Fatalf("错误信息应包含退出码，实际: %v", err)
	}
	if out != "" {
		t.Fatalf("该命令无输出，实际: %q", out)
	}
}

func TestBashStderrKeptOnFailure(t *testing.T) {
	tool := NewBashTool(t.TempDir())

	out, err := tool.Execute(context.Background(), []byte(`{"command":"echo boom >&2; exit 1"}`))
	if err == nil {
		t.Fatal("非零退出码必须返回 error")
	}
	if !strings.Contains(out, "boom") {
		t.Fatalf("失败时 stderr 必须随输出返回，实际: %q", out)
	}
}

func TestBashTimeoutIsError(t *testing.T) {
	tool := &BashTool{workDir: t.TempDir(), timeout: 100 * time.Millisecond}

	_, err := tool.Execute(context.Background(), []byte(`{"command":"sleep 5"}`))
	if err == nil {
		t.Fatal("超时必须返回 error")
	}
	if !strings.Contains(err.Error(), "超时") {
		t.Fatalf("错误信息应说明超时，实际: %v", err)
	}
}

func TestBashRejectsBadArgs(t *testing.T) {
	tool := NewBashTool(t.TempDir())

	cases := map[string]string{
		"空命令":     `{"command":""}`,
		"只有空白":    `{"command":"   "}`,
		"缺字段":     `{}`,
		"非法 JSON": `{"command":`,
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := tool.Execute(context.Background(), []byte(args)); err == nil {
				t.Fatal("非法参数必须返回 error，而不是执行空命令")
			}
		})
	}
}

// 端到端：bash 失败必须经由 Registry 变成 IsError，并带着 stderr 回到模型。
func TestBashFailureThroughRegistry(t *testing.T) {
	root := t.TempDir()
	r := NewRegistry(t.TempDir())
	r.Register(NewBashTool(root))

	res := r.Execute(context.Background(), schema.ToolCall{
		ID:        "1",
		Name:      "bash",
		Arguments: []byte(`{"command":"echo nope >&2; exit 7"}`),
	})
	if !res.IsError {
		t.Fatal("bash 非零退出后 Registry 必须标记 IsError")
	}
	if !strings.Contains(res.Output, "nope") {
		t.Fatalf("stderr 未回传给模型: %q", res.Output)
	}
	if !strings.Contains(res.Output, "退出码 7") {
		t.Fatalf("退出码未回传给模型: %q", res.Output)
	}
}
