package tools_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"

	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

// stubRunner 记录 RunSub 被调用的参数，返回预设结果。
type stubRunner struct {
	capturedPrompt string
	returnSummary  string
	returnErr      error
}

func (s *stubRunner) RunSub(_ context.Context, taskPrompt string, _ tools.Registry, _ interface{}) (string, error) {
	s.capturedPrompt = taskPrompt
	return s.returnSummary, s.returnErr
}

func newSubagent(runner tools.AgentRunner) *tools.SubagentTool {
	reg := tools.NewRegistry("/tmp")
	return tools.NewSubagentTool(runner, reg, nil)
}

// TestSubagentName 确认工具名稳定。
func TestSubagentName(t *testing.T) {
	tool := newSubagent(&stubRunner{})
	if tool.Name() != "spawn_subagent" {
		t.Fatalf("unexpected Name: %q", tool.Name())
	}
}

// TestSubagentMeta 验证元数据：有副作用（exec）、不幂等、超时不为零。
func TestSubagentMeta(t *testing.T) {
	tool := newSubagent(&stubRunner{})
	meta := tool.Meta()
	if meta.SideEffect != schema.SideEffectExec {
		t.Errorf("SideEffect = %q, want %q", meta.SideEffect, schema.SideEffectExec)
	}
	if meta.Idempotent {
		t.Error("SubagentTool should not be idempotent")
	}
	if meta.Timeout <= 0 {
		t.Errorf("Timeout should be positive, got %v", meta.Timeout)
	}
}

// TestSubagentSpec 验证 Spec 也声明了副作用（供旧代码路径使用）。
func TestSubagentSpec(t *testing.T) {
	tool := newSubagent(&stubRunner{})
	if !tool.Spec().SideEffect {
		t.Error("Spec.SideEffect should be true")
	}
}

// TestSubagentDefinition 验证 Definition 有必要的字段。
func TestSubagentDefinition(t *testing.T) {
	tool := newSubagent(&stubRunner{})
	def := tool.Definition()
	if def.Name != "spawn_subagent" {
		t.Errorf("Definition.Name = %q", def.Name)
	}
	if def.Description == "" {
		t.Error("Definition.Description should not be empty")
	}
	schema, ok := def.InputSchema.(map[string]interface{})
	if !ok {
		t.Fatal("InputSchema should be map[string]interface{}")
	}
	props, _ := schema["properties"].(map[string]interface{})
	if _, ok := props["task_prompt"]; !ok {
		t.Error("InputSchema missing task_prompt property")
	}
}

// TestSubagentExecuteSuccess 验证正常路径：runner 返回摘要后 Execute 包装结果。
func TestSubagentExecuteSuccess(t *testing.T) {
	runner := &stubRunner{returnSummary: "探索完毕：发现 3 个函数"}
	tool := newSubagent(runner)

	args, _ := json.Marshal(map[string]string{"task_prompt": "分析 engine 包的调用链"})
	result, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute returned unexpected error: %v", err)
	}
	if runner.capturedPrompt != "分析 engine 包的调用链" {
		t.Errorf("prompt not forwarded: got %q", runner.capturedPrompt)
	}
	if result == "" {
		t.Error("result should not be empty on success")
	}
}

// TestSubagentExecuteRunnerError verifies failures remain errors, not successful summaries.
func TestSubagentExecuteRunnerError(t *testing.T) {
	cause := errkind.Wrap(errkind.Timeout, errors.New("child-timeout"))
	runner := &stubRunner{returnErr: cause}
	tool := newSubagent(runner)

	args, _ := json.Marshal(map[string]string{"task_prompt": "任意任务"})
	result, err := tool.Execute(context.Background(), args)
	if result != "" || !errors.Is(err, cause) || errkind.Of(err) != errkind.Timeout {
		t.Fatalf("runner failure was hidden: result=%q err=%v", result, err)
	}
}

// TestSubagentExecuteBadJSON 验证入参解析失败时返回 error。
func TestSubagentExecuteBadJSON(t *testing.T) {
	tool := newSubagent(&stubRunner{})
	_, err := tool.Execute(context.Background(), json.RawMessage(`{invalid`))
	if err == nil {
		t.Error("expected error on malformed JSON args")
	}
}

// TestSubagentTimeoutPropagation 验证传入已取消的 ctx 时，runner 会感知到（通过 stubRunner 不阻塞，直接返回）。
func TestSubagentTimeoutPropagation(t *testing.T) {
	runner := &stubRunner{returnSummary: "ok"}
	tool := newSubagent(runner)

	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Millisecond)
	defer cancel()
	time.Sleep(5 * time.Millisecond) // 确保 ctx 已超时

	args, _ := json.Marshal(map[string]string{"task_prompt": "timeout test"})
	// stubRunner 本身不检查 ctx，直接返回；主要验证 Execute 在已超时 ctx 下不会 panic。
	_, _ = tool.Execute(ctx, args)
}
