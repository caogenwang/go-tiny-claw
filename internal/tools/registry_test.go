package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

type stubTool struct {
	name       string
	output     string
	err        error
	sideEffect bool
}

func (s *stubTool) Name() string { return s.name }

func (s *stubTool) Definition() schema.ToolDefinition {
	return schema.ToolDefinition{Name: s.name, Description: "stub"}
}

func (s *stubTool) Spec() ToolSpec {
	return ToolSpec{SideEffect: s.sideEffect}
}

func (s *stubTool) Meta() schema.ToolMeta {
	return schema.ToolMeta{SideEffect: schema.SideEffectNone}
}

func (s *stubTool) Execute(context.Context, json.RawMessage) (string, error) {
	return s.output, s.err
}

func TestRegistryToolOrderIsStable(t *testing.T) {
	r := NewRegistry(t.TempDir())
	for _, name := range []string{"read_file", "bash", "write_file", "edit_file"} {
		r.Register(&stubTool{name: name})
	}

	want := []string{"read_file", "bash", "write_file", "edit_file"}
	for round := 0; round < 20; round++ {
		defs := r.GetAvailableTools()
		if len(defs) != len(want) {
			t.Fatalf("第 %d 次取工具清单，数量为 %d，期望 %d", round, len(defs), len(want))
		}
		for i, name := range want {
			if defs[i].Name != name {
				t.Fatalf("第 %d 次取工具清单，位置 %d 是 %q，期望 %q", round, i, defs[i].Name, name)
			}
		}
	}
}

func TestRegistryReRegisterKeepsOrder(t *testing.T) {
	r := NewRegistry(t.TempDir())
	r.Register(&stubTool{name: "a"})
	r.Register(&stubTool{name: "b"})
	r.Register(&stubTool{name: "a"}) // 覆盖，不应重复占位

	defs := r.GetAvailableTools()
	if len(defs) != 2 || defs[0].Name != "a" || defs[1].Name != "b" {
		t.Fatalf("重复注册后工具清单为 %v，期望 [a b]", names(defs))
	}
}

func TestRegistryUnknownTool(t *testing.T) {
	r := NewRegistry(t.TempDir())
	res := r.Execute(context.Background(), schema.ToolCall{ID: "1", Name: "nope"})
	if !res.IsError {
		t.Fatal("调用未注册的工具应返回 IsError")
	}
}

func TestRegistryMiddlewareReject(t *testing.T) {
	r := NewRegistry(t.TempDir())
	r.Register(&stubTool{name: "danger", output: "不该被执行"})
	r.Use(func(context.Context, schema.ToolCall) (bool, string) {
		return false, "测试拦截"
	})

	res := r.Execute(context.Background(), schema.ToolCall{ID: "1", Name: "danger"})
	if !res.IsError {
		t.Fatal("被中间件拦截应返回 IsError")
	}
	if !strings.Contains(res.Output, "测试拦截") {
		t.Fatalf("拒绝理由未回传给模型: %q", res.Output)
	}
}

// 工具返回 error 时，已捕获的输出（如 stderr）必须一并交给模型，
// 否则模型只看到"命令失败"，无法据此修正。
func TestRegistryPreservesOutputOnError(t *testing.T) {
	r := NewRegistry(t.TempDir())
	r.Register(&stubTool{
		name:   "bash",
		output: "bash: foo: command not found",
		err:    errors.New("命令以退出码 127 失败"),
	})

	res := r.Execute(context.Background(), schema.ToolCall{ID: "1", Name: "bash"})
	if !res.IsError {
		t.Fatal("工具返回 error 时应标记 IsError")
	}
	if !strings.Contains(res.Output, "command not found") {
		t.Fatalf("输出丢失，模型无法据此修正: %q", res.Output)
	}
	if !strings.Contains(res.Output, "退出码 127") {
		t.Fatalf("错误原因丢失: %q", res.Output)
	}
}

func names(defs []schema.ToolDefinition) []string {
	out := make([]string, len(defs))
	for i, d := range defs {
		out[i] = d.Name
	}
	return out
}
