package eval

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/engine"
	"github.com/caogenwang/go-tiny-claw/internal/observability"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/provider"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

// TestCase 定义了一个需要 Agent 去完成并验证的独立任务
type TestCase struct {
	ID             string // 用例唯一标识
	Name           string // 用例名称
	SetupScript    string // 【可选】在 Agent 运行前执行的 bash 脚本 (用于初始化靶机代码)
	TaskPrompt     string // 发送给 Agent 的任务指令
	ValidateScript string // 【核心】在 Agent 运行结束后执行的 bash 校验脚本。exit 0 视为成功，其他视为失败
	MaxTurns       int    // 允许 Agent 尝试的最大轮数 (超时算失败)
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
}

// 终止原因。区分「预算耗尽」与「崩溃」是归因的前提：
// 前者说明模型没收敛，后者说明 harness 有缺陷，两者的改法完全不同。
const (
	ReasonPass             = "pass"
	ReasonMaxTurns         = "max_turns"
	ReasonError            = "error"
	ReasonValidationFailed = "validation_failed"
)

type BenchmarkRunner struct {
	llm       provider.LLMProvider
	modelName string
}

// NewBenchmarkRunner 接收任意 provider，因此同一套用例可以在本地模型与云端模型上跑出可比的结果。
func NewBenchmarkRunner(llm provider.LLMProvider, model string) *BenchmarkRunner {
	return &BenchmarkRunner{llm: llm, modelName: model}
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

// RunSuite 执行一组评测集，并返回跑分报告
func (b *BenchmarkRunner) RunSuite(ctx context.Context, testcases []TestCase) {
	log.Println("==================================================")
	log.Printf("🚀 启动自动化 Harness Benchmark 评估... | 模型: %s\n", b.modelName)
	log.Println("==================================================")

	var results []TestResult
	passedCount := 0
	totalCost := 0.0
	totalTurns := 0
	totalToolCalls := 0

	for _, tc := range testcases {
		log.Printf("\n>>> ⏳ 正在执行用例 [%s]: %s\n", tc.ID, tc.Name)

		res := b.runSingleTest(ctx, tc)
		results = append(results, res)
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
	log.Printf("总消耗成本: ¥%.6f\n", totalCost)
	log.Println("==================================================")
}

func (b *BenchmarkRunner) runSingleTest(ctx context.Context, tc TestCase) TestResult {
	startTime := time.Now()

	// 1. 为每个用例创建一个绝对干净的沙箱目录 (物理隔离)。
	// 放在 _bench/ 下：go 工具链忽略下划线开头的目录，用例产物不会污染 go build ./...
	workDir, _ := os.Getwd()
	workDir += fmt.Sprintf("/workspace/_bench/%s_%d", tc.ID, time.Now().Unix())
	_ = os.MkdirAll(workDir, 0755)

	// 2. (可选) 执行 Setup 脚本准备靶机代码
	if tc.SetupScript != "" {
		cmd := exec.Command("bash", "-c", tc.SetupScript)
		cmd.Dir = workDir
		if err := cmd.Run(); err != nil {
			return TestResult{TestCaseID: tc.ID, Passed: false, Reason: ReasonError, ErrorMsg: "靶机 Setup 失败"}
		}
	}

	// 3. 组装具备打点能力 (Tracker) 的引擎
	// 每条用例一份独立的事件日志，跑分失败时可以按日志回放定位
	sess, err := session.Start(filepath.Join(workDir, ".claw", "sessions", tc.ID+".jsonl"), tc.ID, workDir, b.modelName)
	if err != nil {
		return TestResult{TestCaseID: tc.ID, Passed: false, Reason: ReasonError, ErrorMsg: fmt.Sprintf("创建会话失败: %v", err)}
	}
	defer sess.Close()

	trackedProvider := observability.NewCostTracker(b.llm, b.modelName)
	counter := &countingProvider{next: trackedProvider}

	registry := &countingRegistry{Registry: tools.NewRegistry(workDir)}
	registry.Register(tools.NewReadFileTool(workDir))
	registry.Register(tools.NewWriteFileTool(workDir))
	registry.Register(tools.NewBashTool(workDir))
	registry.Register(tools.NewEditFileTool(workDir))

	// 跑分要在真实工作区里写文件、执行命令，因此显式授予全部权限。
	opts := []engine.EngineOption{engine.WithPolicy(policy.AllowAll)}
	if tc.MaxTurns > 0 {
		opts = append(opts, engine.WithMaxTurns(tc.MaxTurns))
	}
	eng := engine.NewAgentEngine(counter, registry, false, false, opts...)

	// 4. 让 Agent 开始干活
	// 我们传入一个空的 reporter 屏蔽普通日志，防止刷屏
	err = eng.Run(ctx, sess, tc.TaskPrompt, nil)
	turns, toolCalls := counter.calls, registry.execs

	usage, usageErr := sess.Usage()
	if usageErr != nil {
		log.Printf("[Bench] ⚠️ 用例 %s 读取用量失败: %v\n", tc.ID, usageErr)
	}
	cost := observability.CostCNY(b.modelName, usage.PromptTokens, usage.CompletionTokens)

	if err != nil {
		reason, msg := ReasonError, fmt.Sprintf("Agent 崩溃: %v", err)
		if errors.Is(err, engine.ErrMaxTurnsExceeded) {
			reason = ReasonMaxTurns
			msg = fmt.Sprintf("轮数预算耗尽（%d 轮），任务未完成", turns)
		}
		return TestResult{
			TestCaseID: tc.ID,
			Passed:     false,
			Reason:     reason,
			Turns:      turns,
			ToolCalls:  toolCalls,
			DurationMs: time.Since(startTime).Milliseconds(),
			ErrorMsg:   msg,
		}
	}

	// 5. 【核心断言】Agent 跑完了，我们来验收成果！
	cmd := exec.Command("bash", "-c", tc.ValidateScript)
	cmd.Dir = workDir
	out, err := cmd.CombinedOutput()

	duration := time.Since(startTime).Milliseconds()

	if err != nil {
		return TestResult{
			TestCaseID:   tc.ID,
			Passed:       false,
			Reason:       ReasonValidationFailed,
			Turns:        turns,
			ToolCalls:    toolCalls,
			TotalCostCNY: cost,
			DurationMs:   duration,
			ErrorMsg:     fmt.Sprintf("%s\n产物:\n%s", strings.TrimSpace(string(out)), describeArtifacts(workDir)),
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
