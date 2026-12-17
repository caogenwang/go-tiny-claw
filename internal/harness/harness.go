// Package harness 把业务、模型、工具与会话装配成一次可运行的任务。
//
// 它只做装配：不判断业务语义，也没有任何按业务分支的开关。
// 入口（CLI、机器人、跑分）之间的差异全部体现在 business.Business 与 Options 里。
package harness

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/engine"
	"github.com/caogenwang/go-tiny-claw/internal/observability"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/provider"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/skills"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

// Options 只含运行参数，不含业务语义。
type Options struct {
	Verification *VerificationPlan // nil: execution only, not a verified deliverable
	RunID        string            // optional trusted host binding
	// Skills is an already authorized snapshot. Nil disables all skill discovery.
	Skills *skills.Registry
	// EnableSkillTool separately opts into model-initiated loading.
	EnableSkillTool bool
	// WorkDir 是工具与文件系统边界所在的工作区。
	WorkDir string
	// Model 写进会话日志并用于计价。
	Model string
	// Provider 是底层模型实现，必填。
	Provider provider.LLMProvider
	// SessionID 相同即续跑同一份事件日志。
	SessionID string
	// Prompt 是本次交给 agent 的任务。
	Prompt string
	// Thinking 为真时先请求一次思考阶段。
	Thinking bool
	// Reporter 接收运行过程，可为 nil。
	Reporter engine.Reporter
	// MaxTurns/MaxTokens/MaxDuration 是三道预算，非正数表示不限（轮数除外，按引擎默认值）。
	MaxTurns    int
	MaxTokens   int
	MaxDuration time.Duration
	// Compact 是上下文压缩策略；零值禁用（默认）。
	Compact session.CompactPolicy
	// SummaryProvider 是压缩时专用的廉价摘要模型；nil 时用主 Provider。
	SummaryProvider provider.LLMProvider
	// Approver 是审批通道：策略返回 Ask 时由它决定是否放行。为 nil 时 Ask 按拒绝处理。
	Approver policy.Approver
	// Inbox 是运行期输入通道：Run 在轮边界排空它，实现「运行中插话」。为 nil 表示不接受中途输入。
	Inbox *engine.Inbox
	// OpenSession supplies a bound session resource; nil keeps the CLI JSONL default.
	// It transfers ownership on return, even on error. A successful result must
	// match SessionID/WorkDir/Model. It does not add a business registration point.
	OpenSession func(context.Context) (*session.Session, bool, error)
	// TraceDir is the trace root, not the tool root. Empty keeps the CLI default.
	TraceDir string
	// TraceOutput replaces default trace file export and is exclusive with TraceDir.
	// Its trusted implementation bounds cleanup I/O and joins actual operations.
	// The Span is derived from the whole session, not a per-task event interval.
	// The supplied cleanup context retains values but not execution cancellation.
	// Errors are returned; Session ownership remains with the Result's caller.
	TraceOutput func(context.Context, *observability.Span) error
	// SpillOutput replaces oversized tool output storage, never its inline bound.
	// Nil keeps the CLI default. A sink failure cannot fall back to the workspace.
	SpillOutput tools.OutputSink
	// OnSession 在会话打开后、任务开始前回调一次，用于展示会话路径与是否续跑。
	OnSession func(sess *session.Session, resumed bool)
	// WrapProvider 与 WrapRegistry 供评测在不改内核的前提下加计数与打点；为 nil 表示不包装。
	WrapProvider func(provider.LLMProvider) provider.LLMProvider
	WrapRegistry func(tools.Registry) tools.Registry
}

var ErrRecoveryRequired = errors.New("本地任务中断或工具副作用不明，请用 -inspect-task 核实结果，重新规划后使用新的会话 ID")

// Result 是一次运行的产物。Session 由调用方负责 Close。
type Result struct {
	Session *session.Session
	// Resumed 表示复用了已有的事件日志。
	Resumed bool
	Usage   session.Usage
	Run     *observability.RunMetrics // nil when this run has no committed end
}

// Run 装配并执行一次任务。
//
// 业务未提供 Policy 时，引擎默认拒绝有副作用的工具——装配不会替业务放行。
func Run(ctx context.Context, b business.Business, opts Options) (*Result, error) {
	if opts.Provider == nil {
		return nil, errors.New("组装失败：缺少 provider")
	}
	if opts.WorkDir == "" || opts.SessionID == "" {
		return nil, errors.New("组装失败：缺少工作区或会话 ID")
	}
	if opts.TraceOutput != nil && opts.TraceDir != "" {
		return nil, errors.New("组装失败：trace 输出资源不能同时指定目录和导出器")
	}

	var plan VerificationPlan
	if opts.Verification != nil {
		plan = *opts.Verification
		plan.RequiredKeys = append([]string(nil), plan.RequiredKeys...)
		if err := plan.validate(opts.OpenSession == nil && opts.SpillOutput == nil); err != nil {
			return nil, err
		}
	}
	var sess *session.Session
	var resumed bool
	var err error
	if opts.OpenSession != nil {
		sess, resumed, err = opts.OpenSession(ctx)
		if err == nil && (sess == nil || sess.ID != opts.SessionID || sess.WorkDir != opts.WorkDir || sess.Model != opts.Model) {
			err = errors.New("会话资源与运行参数不匹配")
		}
	} else {
		sessPath := filepath.Join(opts.WorkDir, ".claw", "sessions", opts.SessionID+".jsonl")
		sess, resumed, err = session.OpenOrStart(sessPath, opts.SessionID, opts.WorkDir, opts.Model)
	}
	if err != nil {
		if sess != nil {
			err = errors.Join(err, sess.Close())
		}
		return nil, fmt.Errorf("打开会话失败: %w", err)
	}

	// A local crash is not an invitation to reissue a previous tool request.
	// Custom stores have their own authorized recovery and scheduling rules.
	if resumed && opts.OpenSession == nil {
		events, readErr := sess.Events(ctx)
		if readErr != nil {
			return nil, errors.Join(readErr, sess.Close())
		}
		state, readErr := session.DeriveTaskState(events)
		if readErr != nil {
			return nil, errors.Join(readErr, sess.Close())
		}
		if state.NeedsReview() {
			return nil, errors.Join(ErrRecoveryRequired, sess.Close())
		}
	}
	if opts.OnSession != nil {
		opts.OnSession(sess, resumed)
	}

	registry := tools.NewRegistryWithOutput(opts.WorkDir, opts.SpillOutput)
	if opts.WrapRegistry != nil {
		registry = opts.WrapRegistry(registry)
	}
	if b.Tools != nil {
		for _, tool := range b.Tools(opts.WorkDir) {
			registry.Register(tool)
		}
	}

	var p provider.LLMProvider = opts.Provider
	if opts.WrapProvider != nil {
		p = opts.WrapProvider(p)
	}

	prompt := opts.Prompt
	if opts.Skills != nil {
		run := skills.NewRun(opts.Skills, func(name string) bool {
			if name == "spawn_subagent" && b.EnableSubagent {
				return true
			}
			_, ok := registry.Spec(name)
			return ok
		})
		if opts.EnableSkillTool {
			registry.Register(tools.NewRunSkillTool(run))
		}
		load, rest, loadErr := run.Resolve(prompt)
		if loadErr != nil {
			return nil, errors.Join(fmt.Errorf("激活技能失败: %w", loadErr), sess.Close())
		}
		if load.Body != "" {
			b.Prompt.Playbook = strings.TrimRight(b.Prompt.Playbook, "\n") + "\n\n# 激活技能\n" + load.Body
			b.Prompt.SkillBindings = load.Bindings
			if rest != "" {
				prompt = rest
			}
		}
		if opts.EnableSkillTool {
			b.Prompt.Playbook += run.Index()
		}
	}

	engineOpts := []engine.EngineOption{
		engine.WithPrompt(b.Prompt),
		engine.WithRunIdentity(opts.RunID, opts.Model),
		// nil 策略不生效，引擎保留默认拒绝。
		engine.WithPolicy(b.Policy),
	}
	if opts.Verification != nil {
		engineOpts = append(engineOpts, engine.WithVerification(plan.verify, plan.MaxRepairs))
	}
	if opts.MaxTurns > 0 {
		engineOpts = append(engineOpts, engine.WithMaxTurns(opts.MaxTurns))
	}
	if opts.MaxTokens > 0 {
		engineOpts = append(engineOpts, engine.WithMaxTokens(opts.MaxTokens))
	}
	if opts.MaxDuration > 0 {
		engineOpts = append(engineOpts, engine.WithMaxDuration(opts.MaxDuration))
	}
	// 零值策略不生效，压缩默认关闭。
	if opts.Compact.TriggerTokens > 0 && opts.Compact.RetainTurns > 0 {
		engineOpts = append(engineOpts, engine.WithCompactPolicy(opts.Compact))
	}
	// 专用摘要模型：为 nil 时 summarize() 回退到主 provider。
	if opts.SummaryProvider != nil {
		engineOpts = append(engineOpts, engine.WithSummaryProvider(opts.SummaryProvider))
	}
	// 审批通道为 nil 时不装配，Ask 仍按拒绝处理。
	if opts.Approver != nil {
		engineOpts = append(engineOpts, engine.WithApprover(opts.Approver))
	}
	// 运行期输入通道为 nil 时不装配，Run 不接受中途输入。
	if opts.Inbox != nil {
		engineOpts = append(engineOpts, engine.WithInbox(opts.Inbox))
	}

	eng := engine.NewAgentEngine(p, registry, opts.Thinking, engineOpts...)

	// 注册 SubagentTool：它需要 engine 和 registry，因此在 engine 创建后单独注册。
	// 子智能体只能访问只读工具，通过 readOnlyRegistry 限制。
	if b.EnableSubagent {
		readOnlyRegistry := tools.NewRegistryWithOutput(opts.WorkDir, opts.SpillOutput)
		readOnlyRegistry.Register(tools.NewReadFileTool(opts.WorkDir))
		readOnlyRegistry.Register(tools.NewBashTool(opts.WorkDir))
		registry.Register(tools.NewSubagentTool(eng, readOnlyRegistry, opts.Reporter))
	}

	before := sess.Sequence()
	runErr := eng.Run(ctx, sess, prompt, opts.Reporter)

	// trace 是事件日志的派生产物：跑完从日志派生并落盘，丢了可从日志重算（I8）。
	traceDir := opts.TraceDir
	if traceDir == "" {
		traceDir = opts.WorkDir
	}
	// Only a newly committed end may identify the current run on resume.
	var current *observability.RunMetrics
	cleanupCtx := context.WithoutCancel(ctx)
	events, readErr := sess.Events(cleanupCtx)
	if readErr != nil {
		if opts.TraceOutput != nil {
			runErr = errors.Join(runErr, fmt.Errorf("读取 trace 事件失败: %w", readErr))
		}
	} else {
		trace := observability.DeriveTrace(events)
		if len(events) > 0 && len(trace.Runs) > 0 {
			last := events[len(events)-1]
			var end session.SessionEnd
			if last.Seq > before && last.Type == session.TypeSessionEnd && last.Decode(&end) == nil && end.Run != nil {
				current = &trace.Runs[len(trace.Runs)-1]
			}
		}
		if opts.TraceOutput != nil {
			if exportErr := opts.TraceOutput(cleanupCtx, trace); exportErr != nil {
				runErr = errors.Join(runErr, fmt.Errorf("导出 trace 失败: %w", exportErr))
			}
		} else {
			_ = observability.ExportTraceToFile(trace, traceDir, opts.SessionID)
		}
	}

	usage, err := sess.Usage()
	if err != nil {
		return nil, errors.Join(runErr, fmt.Errorf("读取会话用量失败: %w", err), sess.Close())
	}
	return &Result{Session: sess, Resumed: resumed, Usage: usage, Run: current}, runErr
}
