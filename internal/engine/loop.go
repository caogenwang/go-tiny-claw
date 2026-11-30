package engine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"

	ctxpkg "github.com/yourname/go-tiny-claw/internal/context"
	"github.com/yourname/go-tiny-claw/internal/observability"
	"github.com/yourname/go-tiny-claw/internal/provider"
	"github.com/yourname/go-tiny-claw/internal/schema"
	"github.com/yourname/go-tiny-claw/internal/tools"
)

// DefaultMaxTurns 是主循环的默认轮数上限：达到后 Run 结束并返回 ErrMaxTurnsExceeded。
const DefaultMaxTurns = 25

// ErrMaxTurnsExceeded 表示主循环耗尽轮数仍未自然结束（模型仍在请求工具）。
var ErrMaxTurnsExceeded = errors.New("达到最大轮数上限")

// EngineOption 在构造时调整引擎参数，保持既有的四参数调用方式不变。
type EngineOption func(*AgentEngine)

// WithMaxTurns 设置主循环轮数上限，用于限制单次任务的最大成本；非正数按 DefaultMaxTurns 处理。
func WithMaxTurns(n int) EngineOption {
	return func(e *AgentEngine) {
		if n > 0 {
			e.maxTurns = n
		}
	}
}

type AgentEngine struct {
	provider       provider.LLMProvider
	registry       tools.Registry
	EnableThinking bool
	PlanMode       bool
	maxTurns       int
	compactor      *ctxpkg.Compactor
	recovery       *ctxpkg.RecoveryManager
	injector       *ReminderInjector // 【新增】提醒注入器
}

func NewAgentEngine(p provider.LLMProvider, r tools.Registry, enableThinking bool, planMode bool, opts ...EngineOption) *AgentEngine {
	e := &AgentEngine{
		provider:       p,
		registry:       r,
		EnableThinking: enableThinking,
		PlanMode:       planMode,
		maxTurns:       DefaultMaxTurns,
		compactor:      ctxpkg.NewCompactor(200000, 6),
		recovery:       ctxpkg.NewRecoveryManager(),
		injector:       NewReminderInjector(), // 【初始化注入器】
	}
	for _, opt := range opts {
		opt(e)
	}
	return e
}

func (e *AgentEngine) Run(ctx context.Context, session *ctxpkg.Session, reporter Reporter) error {
	log.Printf("[Engine] 唤醒会话 [%s]，锁定工作区: %s (PlanMode: %v)\n", session.ID, session.WorkDir, e.PlanMode)

	// 【埋点 1】：开启 Root Span，记录整个任务的生命周期
	ctx, rootSpan := observability.StartSpan(ctx, "Agent.Run")
	rootSpan.AddAttribute("SessionID", session.ID)
	rootSpan.AddAttribute("WorkDir", session.WorkDir)

	// defer 保证在引擎退出时，无论成功失败，都能结束根 Span 并导出 Trace 报告
	defer func() {
		rootSpan.EndSpan()
		_ = observability.ExportTraceToFile(rootSpan, session.WorkDir, session.ID)
		log.Printf("📊 [Tracing] 本次任务的执行回放链路已保存至工作区的 .claw/traces 目录下\n")
	}()

	composer := ctxpkg.NewPromptComposer(session.WorkDir, e.PlanMode)
	systemMsg := composer.Build()

	for turnCount := 1; ; turnCount++ {
		if turnCount > e.maxTurns {
			log.Printf("[Engine] ⛔️ 已达轮数上限 %d，任务中止\n", e.maxTurns)
			return fmt.Errorf("%w（%d 轮），任务未完成已中止", ErrMaxTurnsExceeded, e.maxTurns)
		}

		finished, err := e.runTurn(ctx, session, reporter, systemMsg, turnCount)
		if err != nil {
			return err
		}
		if finished {
			return nil
		}
	}
}

// failedCall 记录一次失败的工具调用，供死循环检测按整批而不是按批内第一个工具判定。
type failedCall struct {
	call   schema.ToolCall
	result schema.ToolResult
}

// runTurn 执行一轮「组上下文 → 推理 → 执行工具」。
// finished 为 true 表示模型本轮没有再请求工具，主循环可以结束。
//
// 单独成函数是为了让 turnSpan 的生命周期覆盖本轮而不是整个 Run：
// 把 defer 写在 for 里会让所有 Turn 的耗时都等于总时长，Trace 失去归因价值。
func (e *AgentEngine) runTurn(
	ctx context.Context,
	session *ctxpkg.Session,
	reporter Reporter,
	systemMsg schema.Message,
	turnCount int,
) (finished bool, err error) {
	// 【埋点 2】：记录单次 Turn 循环
	turnCtx, turnSpan := observability.StartSpan(ctx, fmt.Sprintf("Turn-%d", turnCount))
	defer turnSpan.EndSpan()

	availableTools := e.registry.GetAvailableTools()
	workingMemory := session.GetWorkingMemory(20)

	// 由于 WorkingMemory 截断可能导致首条变成了 Assistant，
	// 我们必须在它前面强行插入一条占位的 User 消息来“稳住协议”。
	if len(workingMemory) > 0 && workingMemory[0].Role != schema.RoleUser {
		dummyUser := schema.Message{
			Role:    schema.RoleUser,
			Content: "[系统占位符] 这是为了保持上下文连贯性而注入的断点标记。请继续执行你刚才的任务。",
		}
		workingMemory = append([]schema.Message{dummyUser}, workingMemory...)
	}

	contextHistory := make([]schema.Message, 0, len(workingMemory)+1)
	contextHistory = append(contextHistory, systemMsg)
	contextHistory = append(contextHistory, workingMemory...)
	compactedContext := e.compactor.Compact(contextHistory)

	// 记录发给模型的实际上下文大小，非常有助于排查幻觉
	turnSpan.AddAttribute("context_message_count", len(compactedContext))

	var currentTurnThinkingContent string

	// Phase 1: Thinking
	if e.EnableThinking {
		if reporter != nil {
			reporter.OnThinking(turnCtx) // 传递带有 trace 的 turnCtx
		}

		// 【埋点 3】：记录 Thinking 调用
		thinkCtx, thinkSpan := observability.StartSpan(turnCtx, "LLM.Thinking")
		thinkResp, thinkErr := e.provider.Generate(thinkCtx, compactedContext, nil)
		thinkSpan.EndSpan() // 结束思考跨度

		if thinkErr != nil {
			return false, fmt.Errorf("Thinking 阶段失败: %w", thinkErr)
		}
		if thinkResp.Content != "" {
			currentTurnThinkingContent = thinkResp.Content
			compactedContext = append(compactedContext, *thinkResp)
		}
	}

	// Phase 2: Action

	// 【埋点 4】：记录 Action 调用
	actCtx, actSpan := observability.StartSpan(turnCtx, "LLM.Action")
	actionResp, err := e.provider.Generate(actCtx, compactedContext, availableTools)
	actSpan.EndSpan() // 结束行动跨度

	if err != nil {
		return false, fmt.Errorf("Action 阶段失败: %w", err)
	}

	finalAssistantMsg := schema.Message{
		Role:      schema.RoleAssistant,
		Content:   strings.TrimSpace(currentTurnThinkingContent + "\n" + actionResp.Content),
		ToolCalls: actionResp.ToolCalls,
	}
	session.Append(finalAssistantMsg)

	if actionResp.Content != "" && reporter != nil {
		reporter.OnMessage(turnCtx, actionResp.Content)
	}

	if len(actionResp.ToolCalls) == 0 {
		return true, nil
	}

	observationMsgs := make([]schema.Message, len(actionResp.ToolCalls))
	var wg sync.WaitGroup
	var (
		failedMu sync.Mutex
		failed   []failedCall
	)

	for i, toolCall := range actionResp.ToolCalls {
		wg.Add(1)

		go func(idx int, call schema.ToolCall) {
			defer wg.Done()

			if reporter != nil {
				reporter.OnToolCall(turnCtx, call.Name, string(call.Arguments))
			}

			// 此时，传给 Registry 的 ctx 是带有当前 Turn 的上下文。
			// 并且由于是并发执行，多个工具的 Span 会平行地挂在 Turn 节点下！
			result := e.registry.Execute(turnCtx, call)

			finalOutput := result.Output
			if result.IsError {
				finalOutput = e.recovery.AnalyzeAndInject(call.Name, result.Output)
			}

			if reporter != nil {
				displayOutput := finalOutput
				if len(displayOutput) > 200 {
					displayOutput = displayOutput[:200] + "... (已截断)"
				}
				reporter.OnToolResult(turnCtx, call.Name, displayOutput, result.IsError)
			}

			observationMsgs[idx] = schema.Message{
				Role:       schema.RoleUser,
				Content:    finalOutput,
				ToolCallID: call.ID,
			}

			if result.IsError {
				failedMu.Lock()
				failed = append(failed, failedCall{call: call, result: result})
				failedMu.Unlock()
			}
		}(i, toolCall)
	}

	wg.Wait()

	session.Append(observationMsgs...)

	// 【核心防线】：在进入下一轮前，进行死循环探测与注入。
	// 整批全部成功才重置计数；只要有一个失败就按各自的参数指纹累计。
	if len(failed) == 0 {
		e.injector.Reset()
	} else {
		for _, f := range failed {
			if reminderMsg := e.injector.CheckAndInject(f.call, f.result); reminderMsg != nil {
				session.Append(*reminderMsg)
				break
			}
		}
	}

	return false, nil
}

// RunSub 是专为 Subagent 拉起的一次性受限循环。
// 它不依赖外部 Session，打完就跑。
// Reporter：为了让用户在终端看到子智能体的工作轨迹，我们将主线程的 Reporter 透传进来，并打上特殊标记。
func (e *AgentEngine) RunSub(ctx context.Context, taskPrompt string, readOnlyRegistry tools.Registry, reporter any) (string, error) {

	// 【核心优化】：子智能体极其容易偷懒。我们必须在 System Prompt 中严厉警告它必须使用工具！
	contextHistory := []schema.Message{
		{
			Role: schema.RoleSystem,
			Content: `你是一个专门负责深度探索的探路者 (Explorer Subagent)。
你的任务是根据主架构师的指令，在当前工作区内仔细阅读代码、查阅日志，搜集足够的信息。

【核心纪律】
1. 你必须、且只能依靠内置工具（如 bash 的 find/grep，或 read_file）去寻找答案。绝对不允许凭空捏造或猜测！
2. 如果你没有找到确切的答案，你必须继续使用工具深入搜索。
3. 当且仅当你找到了确切的线索后，停止调用工具，直接输出一段纯文本作为你的终极汇报。主架构师会根据你的汇报来做下一步决策。`,
		},
		{
			Role:    schema.RoleUser,
			Content: taskPrompt,
		},
	}

	// 限制子智能体最多只能跑 10 个 Turn，防止它自己卡死
	const maxSubTurns = 10
	turnCount := 0

	for {
		turnCount++
		if turnCount > maxSubTurns {
			return "", fmt.Errorf("子智能体探索过于深入，超过 %d 轮被强制召回，请主 Agent 给它更明确的指令", maxSubTurns)
		}

		// 【驾驭底线】：子智能体仅能获取传入的只读工具注册表
		availableTools := readOnlyRegistry.GetAvailableTools()

		compactedContext := e.compactor.Compact(contextHistory)

		// 子任务要求急速响应，强制关闭主体的慢思考，直接预测行动
		actionResp, err := e.provider.Generate(ctx, compactedContext, availableTools)
		if err != nil {
			return "", fmt.Errorf("子智能体推理失败: %w", err)
		}

		contextHistory = append(contextHistory, *actionResp)

		// 【核心退出条件】：子智能体一旦不调用工具了，说明它做好了总结汇报
		if len(actionResp.ToolCalls) == 0 {
			// 直接将它的这段汇报内容剥离出来返回给上层
			return actionResp.Content, nil
		}

		// 执行只读工具的并发循环
		observationMsgs := make([]schema.Message, len(actionResp.ToolCalls))
		var wg sync.WaitGroup

		for i, toolCall := range actionResp.ToolCalls {
			wg.Add(1)
			go func(idx int, call schema.ToolCall) {
				defer wg.Done()

				// 【可视化的关键】：让终端用户看到 Subagent 正在干嘛
				var r Reporter
				if reporter != nil {
					r = reporter.(Reporter)
					r.OnToolCall(ctx, fmt.Sprintf("[Subagent] %s", call.Name), string(call.Arguments))
				}

				result := readOnlyRegistry.Execute(ctx, call)

				finalOutput := result.Output
				if result.IsError {
					finalOutput = e.recovery.AnalyzeAndInject(call.Name, result.Output)
				}

				if reporter != nil {
					display := finalOutput
					if len(display) > 200 {
						display = display[:200] + "... (已截断)"
					}
					r.OnToolResult(ctx, fmt.Sprintf("[Subagent] %s", call.Name), display, result.IsError)
				}

				observationMsgs[idx] = schema.Message{
					Role:       schema.RoleUser,
					Content:    finalOutput,
					ToolCallID: call.ID,
				}
			}(i, toolCall)
		}

		wg.Wait()
		contextHistory = append(contextHistory, observationMsgs...)
	}
}
