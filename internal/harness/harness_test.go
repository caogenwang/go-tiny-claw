package harness

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/observability"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

// toolProvider 第一次调用请求指定工具，之后给出纯文本结束任务。
type toolProvider struct {
	tool  string
	args  string
	calls int32
}

func (p *toolProvider) Generate(context.Context, []schema.Message, []schema.ToolDefinition) (*schema.Message, error) {
	// 没有指定工具时就当作「模型不再请求工具」，直接收尾。
	if p.tool == "" {
		return &schema.Message{Role: schema.RoleAssistant, Content: "完成"}, nil
	}
	if atomic.AddInt32(&p.calls, 1) == 1 {
		return &schema.Message{
			Role: schema.RoleAssistant,
			ToolCalls: []schema.ToolCall{{
				ID:        "c1",
				Name:      p.tool,
				Arguments: json.RawMessage(p.args),
			}},
		}, nil
	}
	return &schema.Message{Role: schema.RoleAssistant, Content: "完成"}, nil
}

func writeFileBusiness() business.Business {
	return business.Business{
		Name: "test",
		Tools: func(workDir string) []tools.BaseTool {
			return []tools.BaseTool{tools.NewWriteFileTool(workDir)}
		},
	}
}

// I5 从装配层走一遍：业务不给策略时，写工具被拒，文件根本没有落地。
func TestRunDefaultsToDenyWithoutBusinessPolicy(t *testing.T) {
	workDir := t.TempDir()
	res, err := Run(context.Background(), writeFileBusiness(), Options{
		WorkDir:   workDir,
		Model:     "test-model",
		Provider:  &toolProvider{tool: "write_file", args: `{"path":"made.txt","content":"x"}`},
		SessionID: "deny",
		Prompt:    "写个文件",
	})
	if err != nil {
		t.Fatalf("工具被拒不是运行失败: %v", err)
	}
	defer res.Session.Close()

	if _, err := os.Stat(filepath.Join(workDir, "made.txt")); !os.IsNotExist(err) {
		t.Fatalf("默认策略下文件被创建: %v", err)
	}
}

func TestRunExecutesWhenBusinessGrants(t *testing.T) {
	workDir := t.TempDir()
	b := writeFileBusiness()
	b.Policy = policy.AllowAll

	res, err := Run(context.Background(), b, Options{
		WorkDir:   workDir,
		Model:     "test-model",
		Provider:  &toolProvider{tool: "write_file", args: `{"path":"made.txt","content":"x"}`},
		SessionID: "allow",
		Prompt:    "写个文件",
	})
	if err != nil {
		t.Fatalf("运行失败: %v", err)
	}
	defer res.Session.Close()

	if _, err := os.Stat(filepath.Join(workDir, "made.txt")); err != nil {
		t.Fatalf("授予后文件仍未创建: %v", err)
	}
}

// 业务的分层提示要落进 system/prompt：L1 出现，且 L0 仍在。
func TestRunWritesPromptLayers(t *testing.T) {
	workDir := t.TempDir()
	res, err := Run(context.Background(), business.Business{
		Name:   "test",
		Tools:  func(string) []tools.BaseTool { return nil },
		Prompt: business.PromptLayers{Role: "运维值守助手"},
	}, Options{WorkDir: workDir, Model: "test-model", Provider: &toolProvider{}, SessionID: "prompt", Prompt: "你好"})
	if err != nil {
		t.Fatalf("运行失败: %v", err)
	}
	defer res.Session.Close()

	events, err := session.Read(res.Session.Path())
	if err != nil {
		t.Fatalf("读取事件日志: %v", err)
	}
	var prompt string
	for _, ev := range events {
		if ev.Type != session.TypeSystemPrompt {
			continue
		}
		var d session.SystemPrompt
		if err := ev.Decode(&d); err != nil {
			t.Fatalf("解析 system/prompt: %v", err)
		}
		prompt = d.Content
	}
	for _, want := range []string{"go-tiny-claw", "运维值守助手"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("系统提示缺少 %q: %s", want, prompt)
		}
	}
}

// 同一 SessionID 再跑一次是续跑，不是新会话。
func TestRunResumesSameSessionID(t *testing.T) {
	workDir := t.TempDir()
	opts := Options{WorkDir: workDir, Model: "test-model", Provider: &toolProvider{}, SessionID: "resume", Prompt: "第一次"}

	first, err := Run(context.Background(), writeFileBusiness(), opts)
	if err != nil {
		t.Fatalf("第一次运行失败: %v", err)
	}
	if first.Resumed {
		t.Fatal("第一次运行不应是续跑")
	}
	first.Session.Close()

	second, err := Run(context.Background(), writeFileBusiness(), Options{WorkDir: workDir, Model: "test-model", Provider: &toolProvider{}, SessionID: "resume", Prompt: "第二次"})
	if err != nil {
		t.Fatalf("第二次运行失败: %v", err)
	}
	defer second.Session.Close()

	if first.Run == nil || second.Run == nil || first.Run.ID == second.Run.ID || second.Run.ModelCount != 1 {
		t.Fatalf("run boundary: %+v, %+v", first.Run, second.Run)
	}
	if !second.Resumed {
		t.Fatal("同一 SessionID 的第二次运行应为续跑")
	}
}

func TestRunRejectsIncompleteOptions(t *testing.T) {
	if _, err := Run(context.Background(), business.Business{}, Options{WorkDir: t.TempDir(), SessionID: "x"}); err == nil {
		t.Fatal("缺少 provider 应报错")
	}
	if _, err := Run(context.Background(), business.Business{}, Options{Provider: &toolProvider{}, SessionID: "x"}); err == nil {
		t.Fatal("缺少工作区应报错")
	}
}

// I8：trace 由 harness 从事件日志派生并落盘；指标也从同一份事件算出，与运行结果一致。
func TestRunExportsDerivedTrace(t *testing.T) {
	workDir := t.TempDir()
	res, err := Run(context.Background(), writeFileBusiness(), Options{
		WorkDir:   workDir,
		Model:     "test-model",
		Provider:  &toolProvider{},
		SessionID: "trace",
		Prompt:    "你好",
	})
	if err != nil {
		t.Fatalf("运行失败: %v", err)
	}
	defer res.Session.Close()

	matches, err := filepath.Glob(filepath.Join(workDir, ".claw", "traces", "trace_*.json"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("期望恰好一个 trace 文件，实际 %v (err=%v)", matches, err)
	}
	raw, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatalf("读取 trace: %v", err)
	}
	var span observability.Span
	if err := json.Unmarshal(raw, &span); err != nil {
		t.Fatalf("解析 trace: %v", err)
	}
	if span.Name != "Session" {
		t.Fatalf("根 Span = %q，期望 Session", span.Name)
	}

	events, err := session.Read(res.Session.Path())
	if err != nil {
		t.Fatalf("读取事件: %v", err)
	}
	m := observability.DeriveMetrics(events, "test-model")
	if m.ModelCalls != 1 {
		t.Fatalf("派生模型调用 = %d，期望 1", m.ModelCalls)
	}
	if m.PromptTokens != res.Usage.PromptTokens || m.CompletionTokens != res.Usage.CompletionTokens {
		t.Fatalf("派生 token = %d/%d，Result.Usage = %d/%d",
			m.PromptTokens, m.CompletionTokens, res.Usage.PromptTokens, res.Usage.CompletionTokens)
	}
}
