package eval

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

// writingProvider 第一次请求写文件，看到工具结果后收尾。它模拟一个「听话但不多做」的模型，
// 让跑分机制的测试不依赖网络与真实模型。
type writingProvider struct{}

func (writingProvider) Generate(_ context.Context, msgs []schema.Message, _ []schema.ToolDefinition) (*schema.Message, error) {
	for _, m := range msgs {
		if m.ToolCallID != "" {
			return &schema.Message{Role: schema.RoleAssistant, Content: "完成"}, nil
		}
	}
	return &schema.Message{
		Role: schema.RoleAssistant,
		ToolCalls: []schema.ToolCall{{
			ID:        "c1",
			Name:      "write_file",
			Arguments: json.RawMessage(`{"path":"made.txt","content":"x"}`),
		}},
	}, nil
}

func newTestRunner(t *testing.T) *BenchmarkRunner {
	t.Helper()
	r := NewBenchmarkRunner(writingProvider{}, "fake-model")
	r.SandboxRoot = t.TempDir()
	return r
}

// 判卷只看物理产物：产物在就通过，不在就是 validation_failed，与模型自述无关。
func TestRunSuiteValidatesArtifacts(t *testing.T) {
	report := newTestRunner(t).RunSuite(context.Background(), []TestCase{
		{
			Track:          TrackHarness,
			ID:             "pass",
			Name:           "写了产物",
			TaskPrompt:     "写一个文件",
			ValidateScript: `test -f made.txt`,
			MaxTurns:       4,
		},
		{
			Track:          TrackModel,
			ID:             "fail",
			Name:           "产物不满足断言",
			TaskPrompt:     "写一个文件",
			ValidateScript: `test -f absent.txt`,
			MaxTurns:       4,
		},
	})

	if len(report.Results) != 2 {
		t.Fatalf("结果数量 = %d，期望 2", len(report.Results))
	}
	if report.Results[0].Reason != ReasonPass {
		t.Fatalf("第一条应为 pass，实际 %s: %s", report.Results[0].Reason, report.Results[0].ErrorMsg)
	}
	if report.Results[1].Reason != ReasonValidationFailed {
		t.Fatalf("第二条应为 validation_failed，实际 %s", report.Results[1].Reason)
	}
}

// 迁移判据 3：跑分器能跑任意业务，不需要改内核。
func TestRunSuiteAcceptsCustomBusiness(t *testing.T) {
	runner := newTestRunner(t).WithBusiness(business.Business{
		Name: "custom",
		Tools: func(workDir string) []tools.BaseTool {
			return []tools.BaseTool{tools.NewWriteFileTool(workDir)}
		},
		Policy: policy.AllowAll,
	})
	report := runner.RunSuite(context.Background(), []TestCase{
		{Track: TrackHarness, ID: "custom", TaskPrompt: "x", ValidateScript: `test -f made.txt`, MaxTurns: 4},
	})
	if got := report.Results[0].Reason; got != ReasonPass {
		t.Fatalf("自定义业务未通过: %s: %s", got, report.Results[0].ErrorMsg)
	}
}

// 两条轨道分开统计：模型轨道失败不应拖累 harness 轨道的通过率。
func TestRunSuiteSplitsTracks(t *testing.T) {
	report := newTestRunner(t).RunSuite(context.Background(), []TestCase{
		{Track: TrackHarness, ID: "h", TaskPrompt: "x", ValidateScript: `test -f made.txt`, MaxTurns: 4},
		{Track: TrackModel, ID: "m", TaskPrompt: "x", ValidateScript: `test -f absent.txt`, MaxTurns: 4},
	})

	if got := report.PassRate(TrackHarness); got != 1 {
		t.Fatalf("harness 轨道通过率 = %f，期望 1", got)
	}
	if got := report.PassRate(TrackModel); got != 0 {
		t.Fatalf("model 轨道通过率 = %f，期望 0", got)
	}
}

// 撞轮数上限是「模型没收敛」，要能与崩溃区分开。
func TestRunSuiteReportsMaxTurns(t *testing.T) {
	report := newTestRunner(t).RunSuite(context.Background(), []TestCase{
		{Track: TrackHarness, ID: "loop", TaskPrompt: "x", ValidateScript: `test -f made.txt`, MaxTurns: 1},
	})

	if got := report.Results[0].Reason; got != ReasonMaxTurns {
		t.Fatalf("终止原因 = %s，期望 %s", got, ReasonMaxTurns)
	}
}

// 内置评测集的两条轨道都要有足够用例，否则通过率没有统计意义。
func TestDefaultSuiteIsBalanced(t *testing.T) {
	suite := DefaultSuite()
	if len(suite) < 10 {
		t.Fatalf("用例数 = %d，至少需要 10 条", len(suite))
	}

	seen := map[string]bool{}
	for _, tc := range suite {
		if tc.ID == "" || seen[tc.ID] {
			t.Fatalf("用例 ID 缺失或重复: %q", tc.ID)
		}
		seen[tc.ID] = true
		if tc.ValidateScript == "" || tc.TaskPrompt == "" {
			t.Fatalf("用例 %s 缺少任务或判卷脚本", tc.ID)
		}
		if tc.Track != TrackHarness && tc.Track != TrackModel {
			t.Fatalf("用例 %s 的轨道未知: %q", tc.ID, tc.Track)
		}
		if tc.MaxTurns <= 0 {
			t.Fatalf("用例 %s 未设置轮数上限", tc.ID)
		}
	}

	count := map[Track]int{}
	for _, tc := range suite {
		count[tc.Track]++
	}
	if count[TrackHarness] < 3 || count[TrackModel] < 3 {
		t.Fatalf("轨道用例过少: harness %d, model %d", count[TrackHarness], count[TrackModel])
	}
}
