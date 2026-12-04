package eval

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/engine"
	"github.com/caogenwang/go-tiny-claw/internal/harness"
	"github.com/caogenwang/go-tiny-claw/internal/observability"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/provider"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

// TestCase 定义了一个需要 Agent 去完成并验证的独立任务
type TestCase struct {
	Track          Track  // 这个用例在测 harness 还是测模型，见 TrackHarness / TrackModel
	ID             string // 用例唯一标识
	Name           string // 用例名称
	SetupScript    string // 【可选】在 Agent 运行前执行的 bash 脚本 (用于初始化靶机代码)
	TaskPrompt     string // 发送给 Agent 的任务指令
	ValidateScript string // 【核心】在 Agent 运行结束后执行的 bash 校验脚本。exit 0 视为成功，其他视为失败
	MaxTurns       int    // 允许 Agent 尝试的最大轮数 (超时算失败)
	// Compact 是这条用例的上下文压缩策略；零值禁用。长任务用例用它触发摘要式压缩。
	Compact session.CompactPolicy
}

// TestResult 存放单次跑分结果
type TestResult struct {
	TestCaseID string
	Passed     bool
	// Reason 说明失败发生在哪一环，取值见 ReasonXxx 常量。
	Reason       string
	Turns        int // 模型调用次数，等于实际执行的轮数
	ToolCalls    int // 工具执行次数
	TotalCostCNY float64
	DurationMs   int64
	ErrorMsg     string
	// FailureCategory 是失败归因分类：model_error（模型逻辑错误）/ tool_error（工具超时/崩溃）/ task_overscope（超预算/资源不存在）
	FailureCategory string
}

// 终止原因。区分「预算耗尽」与「崩溃」是归因的前提：
// 前者说明模型没收敛，后者说明 harness 有缺陷，两者的改法完全不同。
const (
	ReasonPass             = "pass"
	ReasonMaxTurns         = "max_turns"
	ReasonError            = "error"
	ReasonValidationFailed = "validation_failed"
)

// 失败归因分类。按故障发生的层次分三类，便于统计哪类问题是瓶颈。
const (
	CategoryModelError     = "model_error"      // 模型逻辑错误：invalid_args / 推理失败
	CategoryToolError      = "tool_error"       // 工具层错误：timeout / external / internal
	CategoryTaskOverscope  = "task_overscope"   // 任务超纲：超 MaxTurns / 资源不存在
	CategoryValidationFail = "validation_failed" // 验收脚本失败（产物不符合预期）
)

type BenchmarkRunner struct {
	llm       provider.LLMProvider
	modelName string
	// business 是被测业务。默认是内置的 bench 业务；新业务用 WithBusiness 换掉，
	// 跑分器本身不需要改（迁移判据 3）。
	business business.Business
	// SandboxRoot 是每条用例的父目录；留空时为 <当前目录>/workspace/_bench。
	// 测试要把它指到临时目录，避免写进仓库。
	SandboxRoot string
}

// NewBenchmarkRunner 接收任意 provider，因此同一套用例可以在本地模型与云端模型上跑出可比的结果。
func NewBenchmarkRunner(llm provider.LLMProvider, model string) *BenchmarkRunner {
	return &BenchmarkRunner{llm: llm, modelName: model, business: benchBusiness()}
}

// WithBusiness 让跑分使用调用方提供的业务，而不是内置的 bench 业务。
// 新业务第一天就能跑 eval，不需要改内核。
func (b *BenchmarkRunner) WithBusiness(biz business.Business) *BenchmarkRunner {
	b.business = biz
	return b
}

// benchBusiness 是跑分业务：用例要在沙箱目录里写文件、执行命令，因此显式授予全部权限。
func benchBusiness() business.Business {
	return business.Business{
		Name: "bench",
		Tools: func(workDir string) []tools.BaseTool {
			return []tools.BaseTool{
				tools.NewReadFileTool(workDir),
				tools.NewWriteFileTool(workDir),
				tools.NewBashTool(workDir),
				tools.NewEditFileTool(workDir),
			}
		},
		Policy: policy.AllowAll,
	}
}

// countingProvider 只统计调用次数，用于把「轮数」变成可观测的指标。
type countingProvider struct {
	next  provider.LLMProvider
	calls int
}

func (c *countingProvider) Generate(ctx context.Context, msgs []schema.Message, defs []schema.ToolDefinition) (*schema.Message, error) {
	c.calls++
	return c.next.Generate(ctx, msgs, defs)
}

// countingRegistry 统计工具执行次数。嵌入接口，只有 Execute 需要改写。
type countingRegistry struct {
	tools.Registry
	execs int
}

func (c *countingRegistry) Execute(ctx context.Context, call schema.ToolCall) schema.ToolResult {
	c.execs++
	return c.Registry.Execute(ctx, call)
}

// TrackReport 是单条轨道的通过情况。两条轨道分开报，才能区分「模型不行」与「内核不行」。
type TrackReport struct {
	Total  int
	Passed int
}

// FailureStats 汇总各失败分类的计数，便于识别哪层是瓶颈。
type FailureStats struct {
	ModelError     int
	ToolError      int
	TaskOverscope  int
	ValidationFail int
}

// Report 是一次完整跑分的结果。通过率按轨道拆开统计。
type Report struct {
	Model        string
	Results      []TestResult
	ByTrack      map[Track]TrackReport
	TotalCostCNY float64
	Failures      FailureStats
}

// PassRate 返回某条轨道的通过率（0–1）；轨道没有用例时返回 0。
func (r *Report) PassRate(track Track) float64 {
	tr := r.ByTrack[track]
	if tr.Total == 0 {
		return 0
	}
	return float64(tr.Passed) / float64(tr.Total)
}

// RunSuite 执行一组评测集，打印并返回跑分报告
func (b *BenchmarkRunner) RunSuite(ctx context.Context, testcases []TestCase) *Report {
	log.Println("==================================================")
	log.Printf("🚀 启动自动化 Harness Benchmark 评估... | 模型: %s\n", b.modelName)
	log.Println("==================================================")

	report := &Report{Model: b.modelName, ByTrack: map[Track]TrackReport{}}
	passedCount := 0
	totalCost := 0.0
	totalTurns := 0
	totalToolCalls := 0

	for _, tc := range testcases {
		log.Printf("\n>>> ⏳ 正在执行用例 [%s]: %s\n", tc.ID, tc.Name)

		res := b.runSingleTest(ctx, tc)
		report.Results = append(report.Results, res)
		tr := report.ByTrack[tc.Track]
		tr.Total++
		if res.Passed {
			tr.Passed++
		}
		report.ByTrack[tc.Track] = tr
		if !res.Passed {
			switch res.FailureCategory {
			case CategoryModelError:
				report.Failures.ModelError++
			case CategoryToolError:
				report.Failures.ToolError++
			case CategoryTaskOverscope:
				report.Failures.TaskOverscope++
			case CategoryValidationFail:
				report.Failures.ValidationFail++
			}
		}
		totalTurns += res.Turns
		totalToolCalls += res.ToolCalls

		if res.Passed {
			passedCount++
			log.Printf(">>> ✅ 用例 [%s] 通过 | 轮数: %d | 工具调用: %d | 耗时: %dms\n",
				tc.ID, res.Turns, res.ToolCalls, res.DurationMs)
		} else {
			log.Printf(">>> ❌ 用例 [%s] 失败(%s) | 轮数: %d | 工具调用: %d\n    %s\n",
				tc.ID, res.Reason, res.Turns, res.ToolCalls, res.ErrorMsg)
		}
		totalCost += res.TotalCostCNY
	}

	// 打印终极报表
	log.Println("\n================ 🏆 跑分终极报告 ================")
	log.Printf("模型: %s\n", b.modelName)
	log.Printf("总用例数: %d | 成功数: %d | 成功率: %.2f%%\n", len(testcases), passedCount, float64(passedCount)/float64(len(testcases))*100)
	if len(testcases) > 0 {
		log.Printf("平均轮数: %.1f | 平均工具调用: %.1f\n", float64(totalTurns)/float64(len(testcases)), float64(totalToolCalls)/float64(len(testcases)))
	}
	log.Printf("harness 轨道: %d/%d | model 轨道: %d/%d\n",
		report.ByTrack[TrackHarness].Passed, report.ByTrack[TrackHarness].Total,
		report.ByTrack[TrackModel].Passed, report.ByTrack[TrackModel].Total)
	log.Printf("失败归因: 模型错误=%d | 工具错误=%d | 任务超纲=%d | 验收失败=%d\n",
		report.Failures.ModelError, report.Failures.ToolError, report.Failures.TaskOverscope, report.Failures.ValidationFail)
	log.Printf("总消耗成本: ¥%.6f\n", totalCost)
	log.Println("==================================================")
	report.TotalCostCNY = totalCost
	return report
}

func (b *BenchmarkRunner) runSingleTest(ctx context.Context, tc TestCase) TestResult {
	startTime := time.Now()

	// 1. 为每个用例创建一个绝对干净的沙箱目录 (物理隔离)。
	// 放在 _bench/ 下：go 工具链忽略下划线开头的目录，用例产物不会污染 go build ./...
	root := b.SandboxRoot
	if root == "" {
		cwd, _ := os.Getwd()
		root = cwd + "/workspace/_bench"
	}
	workDir := fmt.Sprintf("%s/%s_%d", root, tc.ID, time.Now().UnixNano())
	_ = os.MkdirAll(workDir, 0755)

	// 2. (可选) 执行 Setup 脚本准备靶机代码
	if tc.SetupScript != "" {
		cmd := exec.Command("bash", "-c", tc.SetupScript)
		cmd.Dir = workDir
		if err := cmd.Run(); err != nil {
			return TestResult{TestCaseID: tc.ID, Passed: false, Reason: ReasonError, ErrorMsg: "靶机 Setup 失败"}
		}
	}

	// 3. 装配具备打点能力的运行：每条用例一份独立的事件日志，跑分失败时可以按日志回放定位
	counter := &countingProvider{}
	registry := &countingRegistry{}
	res, err := harness.Run(ctx, b.business, harness.Options{
		WorkDir:   workDir,
		Model:     b.modelName,
		Provider:  b.llm,
		SessionID: tc.ID,
		Prompt:    tc.TaskPrompt,
		MaxTurns:  tc.MaxTurns,
		Compact:   tc.Compact,
		WrapProvider: func(p provider.LLMProvider) provider.LLMProvider {
			counter.next = p
			return counter
		},
		WrapRegistry: func(r tools.Registry) tools.Registry {
			registry.Registry = r
			return registry
		},
	})
	if res != nil {
		defer res.Session.Close()
	}
	toolCalls := registry.execs
	// 轮数从事件派生（I8）：摘要器也会调一次 provider，但它不是任务的一轮，
	// 用调用计数器会把摘要调用算进轮数。
	turns := counter.calls
	if res != nil {
		if events, readErr := session.Read(res.Session.Path()); readErr == nil {
			turns = observability.DeriveMetrics(events, b.modelName).Turns
		}
	}

	var usage session.Usage
	if res != nil {
		usage = res.Usage
	}
	cost := observability.CostCNY(b.modelName, usage.PromptTokens, usage.CompletionTokens)

	if err != nil {
		reason, msg := ReasonError, fmt.Sprintf("Agent 崩溃: %v", err)
		category := CategoryToolError
		if errors.Is(err, engine.ErrMaxTurnsExceeded) || errors.Is(err, engine.ErrBudgetExceeded) {
			reason = ReasonMaxTurns
			msg = fmt.Sprintf("轮数预算耗尽（%d 轮），任务未完成", turns)
			category = CategoryTaskOverscope
		}
		return TestResult{
			TestCaseID:      tc.ID,
			Passed:          false,
			Reason:          reason,
			Turns:           turns,
			ToolCalls:       toolCalls,
			DurationMs:      time.Since(startTime).Milliseconds(),
			ErrorMsg:        msg,
			FailureCategory: category,
		}
	}

	// 5. 【核心断言】Agent 跑完了，我们来验收成果！
	cmd := exec.Command("bash", "-c", tc.ValidateScript)
	cmd.Dir = workDir
	out, err := cmd.CombinedOutput()

	duration := time.Since(startTime).Milliseconds()

	if err != nil {
		return TestResult{
			TestCaseID:      tc.ID,
			Passed:          false,
			Reason:          ReasonValidationFailed,
			Turns:           turns,
			ToolCalls:       toolCalls,
			TotalCostCNY:    cost,
			DurationMs:      duration,
			ErrorMsg:        fmt.Sprintf("%s\n产物:\n%s", strings.TrimSpace(string(out)), describeArtifacts(workDir)),
			FailureCategory: CategoryValidationFail,
		}
	}

	return TestResult{
		TestCaseID:   tc.ID,
		Passed:       true,
		Reason:       ReasonPass,
		Turns:        turns,
		ToolCalls:    toolCalls,
		TotalCostCNY: cost,
		DurationMs:   duration,
	}
}

// describeArtifacts 列出工作区里的文件与大小。
// 验证脚本失败时它通常什么都不打印，而「产物是 0 字节」正是最常见的失败形态。
func describeArtifacts(workDir string) string {
	entries, err := os.ReadDir(workDir)
	if err != nil {
		return "  (无法读取工作区)"
	}
	var b strings.Builder
	for _, e := range entries {
		if e.IsDir() {
			continue // 跳过 .claw 等目录
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		fmt.Fprintf(&b, "  %s (%d bytes)\n", e.Name(), info.Size())
	}
	if b.Len() == 0 {
		return "  (空工作区)"
	}
	return b.String()
}
