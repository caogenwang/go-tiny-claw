package tools

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

// 工具契约测试（I3）：每种失败都要落到闭集里的一个确定取值。
// 只断言 IsError 是不够的——那正是阶段 0 的状态，归因只能到「失败了」。

func execute(t *testing.T, r Registry, name, args string) schema.ToolResult {
	t.Helper()
	return r.Execute(context.Background(), schema.ToolCall{ID: "c1", Name: name, Arguments: json.RawMessage(args)})
}

func wantKind(t *testing.T, res schema.ToolResult, want errkind.Kind) {
	t.Helper()
	if !res.IsError {
		t.Fatalf("期望失败，实际成功: %q", res.Output)
	}
	if res.ErrorKind != want {
		t.Fatalf("error_kind = %q，期望 %q（输出: %q）", res.ErrorKind, want, res.Output)
	}
}

func TestUnknownToolIsInvalidArgs(t *testing.T) {
	res := execute(t, NewRegistry(t.TempDir()), "nope", `{}`)
	wantKind(t, res, errkind.InvalidArgs)
}

func TestMiddlewareRejectIsDenied(t *testing.T) {
	r := NewRegistry(t.TempDir())
	r.Register(&stubTool{name: "danger"})
	r.Use(func(context.Context, schema.ToolCall) (bool, string) { return false, "测试拦截" })

	wantKind(t, execute(t, r, "danger", `{}`), errkind.Denied)
}

// 工具返回未分类的错误时按 harness bug 处理，不允许空分类穿透到日志。
func TestUnclassifiedToolErrorIsInternal(t *testing.T) {
	r := NewRegistry(t.TempDir())
	r.Register(&stubTool{name: "stub", err: errors.New("boom")})

	wantKind(t, execute(t, r, "stub", `{}`), errkind.Internal)
}

func TestBashExitCodeIsClassified(t *testing.T) {
	r := NewRegistry(t.TempDir())
	r.Register(NewBashTool(t.TempDir()))

	wantKind(t, execute(t, r, "bash", `{"command":"exit 3"}`), errkind.ExitCode)
}

func TestBashTimeoutIsClassified(t *testing.T) {
	bash := NewBashTool(t.TempDir())
	bash.timeout = 50 * time.Millisecond

	_, err := bash.Execute(context.Background(), json.RawMessage(`{"command":"sleep 2"}`))
	if got := errkind.Of(err); got != errkind.Timeout {
		t.Fatalf("超时分类 = %q，期望 %q", got, errkind.Timeout)
	}
}

func TestBashEmptyCommandIsInvalidArgs(t *testing.T) {
	_, err := NewBashTool(t.TempDir()).Execute(context.Background(), json.RawMessage(`{"command":"  "}`))
	if got := errkind.Of(err); got != errkind.InvalidArgs {
		t.Fatalf("空命令分类 = %q，期望 %q", got, errkind.InvalidArgs)
	}
}

func TestMissingFileIsNotFound(t *testing.T) {
	dir := t.TempDir()
	res := execute(t, newRegistry(t, NewReadFileTool(dir)), "read_file", `{"path":"nope.txt"}`)
	wantKind(t, res, errkind.NotFound)
}

func TestPathEscapeIsDenied(t *testing.T) {
	dir := t.TempDir()
	registry := NewRegistry(t.TempDir())
	registry.Register(NewReadFileTool(dir))
	registry.Register(NewWriteFileTool(dir))

	wantKind(t, execute(t, registry, "read_file", `{"path":"../../etc/passwd"}`), errkind.Denied)
	wantKind(t, execute(t, registry, "write_file", `{"path":"../escape.txt","content":"x"}`), errkind.Denied)
}

func TestEditStaleTextIsInvalidArgs(t *testing.T) {
	dir := t.TempDir()
	if _, err := NewWriteFileTool(dir).Execute(context.Background(), json.RawMessage(`{"path":"a.txt","content":"hello"}`)); err != nil {
		t.Fatalf("准备文件失败: %v", err)
	}

	res := execute(t, newRegistry(t, NewEditFileTool(dir)), "edit_file",
		`{"path":"a.txt","old_text":"不存在的文本","new_text":"x"}`)
	wantKind(t, res, errkind.InvalidArgs)
}

// newRegistry 注册给定工具；溢写目录取临时目录，避免写进仓库。
func newRegistry(t *testing.T, tools ...BaseTool) Registry {
	r := NewRegistry(t.TempDir())
	for _, tool := range tools {
		r.Register(tool)
	}
	return r
}
