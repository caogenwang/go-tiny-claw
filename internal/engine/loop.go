package engine

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	ctxpkg "github.com/caogenwang/go-tiny-claw/internal/context"
	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/provider"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

// DefaultMaxTurns 是主循环的默认轮数上限：达到后 Run 结束并返回 ErrMaxTurnsExceeded。
const DefaultMaxTurns = 25

// repeatFailureThreshold 是同参连续失败达到该次数后，内核直接拒绝重试（死循环防护）。
// 拒绝理由走 policy/decision，不再伪装成用户发言。
const repeatFailureThreshold = 3

// historyWindow 是每次请求带给模型的历史消息条数上限。
// 它只是窗口，不是压缩：压缩必须以 context/compacted 事件落盘（见 docs/00-design-constraints.md §2.2）。
const historyWindow = 20

// summarySystemPrompt 是摘要器的系统提示：把旧对话压成结构化短摘要，保住早期关键结论。
// 摘要器是 harness 的元调用，不是任务对话——它的输入来自被丢弃的事件，输出写回事件。
const summarySystemPrompt = `你是一个上下文压缩器。把给定的对话历史压成一段简短摘要，供后续继续任务使用。
按四个部分组织，某部分没有内容就省略：
【已完成】已经做完的事和结论
【进行中】当前正在做的事
【待办】还没做、接下来要做的
【关键决策】定下的技术选型、约束、踩过的坑
只保留对继续任务有用的事实，不要复述客套话，不要编造。`

// ErrMaxTurnsExceeded 表示主循环耗尽轮数仍未自然结束（模型仍在请求工具）。
var ErrMaxTurnsExceeded = errors.New("达到最大轮数上限")

// ErrBudgetExceeded 表示 token 或墙钟预算耗尽。轮数是第三道闸，
// 它有自己的错误值 ErrMaxTurnsExceeded：两种中止的处置不同，混成一个值就分不清了。
var ErrBudgetExceeded = errors.New("预算耗尽")

// Inbox 收集运行期间到达的用户消息。Run 在每轮边界排空并落成 user/message 事件，
// 因此中途插话仍是唯一真相、可从日志重建（I1/I2）。Push 不阻塞，Drain 取走并清空。
type Inbox struct {
	mu   sync.Mutex
	msgs []string
}

// Push 追加一条待处理消息，永不阻塞。
func (in *Inbox) Push(msg string) {
	in.mu.Lock()
	in.msgs = append(in.msgs, msg)
	in.mu.Unlock()
}

// Drain 取走并清空全部待处理消息。
func (in *Inbox) Drain() []string {
	in.mu.Lock()
	out := in.msgs
	in.msgs = nil
	in.mu.Unlock()
	return out
}

// HasPending 是否有待处理消息。
func (in *Inbox) HasPending() bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	return len(in.msgs) > 0
}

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

// WithPrompt 设置业务的分层提示；L0 由内核固定，业务改不了。
func WithPrompt(layers business.PromptLayers) EngineOption {
	return func(e *AgentEngine) { e.promptLayers = layers }
}

// WithPolicy 设置业务策略；未设置时用 policy.Default（有副作用的工具一律拒绝）。
// 传 nil 不生效：策略不能因为装配疏忽而退化成放行。
func WithPolicy(f policy.Func) EngineOption {
	return func(e *AgentEngine) {
		if f != nil {
			e.policyFn = f
		}
	}
}

// WithMaxTokens 设置会话累计 token 上限（输入 + 输出，续跑时含历史）。
// 非正数表示不限。判据是「已发生的用量」，因此只在作出下一轮请求前检查。
func WithMaxTokens(n int) EngineOption {
	return func(e *AgentEngine) {
		if n > 0 {
			e.maxTokens = n
		}
	}
}

// WithMaxDuration 设置本次 Run 的墙钟上限；非正数表示不限。
// 到点后当前轮被取消，下一轮开始前按 budget 结束。
func WithMaxDuration(d time.Duration) EngineOption {
	return func(e *AgentEngine) {
		if d > 0 {
			e.maxDuration = d
		}
	}
}

// WithCompactPolicy 设置上下文压缩策略。零值（TriggerTokens 或 RetainTurns 非正）
// 即禁用，与默认行为一致——压缩不因装配疏忽而悄悄开启。
func WithCompactPolicy(p session.CompactPolicy) EngineOption {
	return func(e *AgentEngine) { e.compactPolicy = p }
}

// WithSummaryProvider 注入专门用于摘要的廉价模型。设置后 summarize() 用它而非主 provider。
// 传入 nil 不生效，保留用主 provider 摘要的行为。
func WithSummaryProvider(p provider.LLMProvider) EngineOption {
	return func(e *AgentEngine) {
		if p != nil {
			e.summaryProvider = p
		}
	}
}

// WithTokenCounter 注入 token 计量实现（如真实 tokenizer）。默认按字符近似；
// 传入 nil 不生效，保持默认，避免装配疏忽把计量退化成 nil。
func WithTokenCounter(c session.TokenCounter) EngineOption {
	return func(e *AgentEngine) {
		if c != nil {
			e.tokenCounter = c
		}
	}
}

// WithApprover 装配审批通道：策略返回 Ask 时由它决定是否放行。
// 传入 nil 不生效——未装配审批通道时 Ask 仍按拒绝处理，不放行没人批准的请求。
func WithApprover(a policy.Approver) EngineOption {
	return func(e *AgentEngine) {
		if a != nil {
			e.approver = a
		}
	}
}

// WithInbox 装配运行期输入通道：Run 在轮边界排空它，实现「运行中插话」。
// 传入 nil 表示不接受中途输入（与既有行为一致）。
func WithInbox(in *Inbox) EngineOption {
	return func(e *AgentEngine) { e.inbox = in }
}

type AgentEngine struct {
	verify          verifier
	maxRepairs      int
	runID, model    string
	provider        provider.LLMProvider
	summaryProvider provider.LLMProvider // 可选：专用廉价摘要模型；nil 时用主 provider
	registry        tools.Registry
	EnableThinking  bool
	promptLayers    business.PromptLayers
	maxTurns        int
	maxTokens       int
	maxDuration     time.Duration
	policyFn        policy.Func
	compactPolicy   session.CompactPolicy
	tokenCounter    session.TokenCounter
	approver        policy.Approver
	inbox           *Inbox
	repeatFailures  map[string]int // 同参连续失败次数，decide 据此拦截死循环
	repeatMu        sync.Mutex
}

func NewAgentEngine(p provider.LLMProvider, r tools.Registry, enableThinking bool, opts ...EngineOption) *AgentEngine {
	e := &AgentEngine{
		provider:       p,
		registry:       r,
		EnableThinking: enableThinking,
		maxTurns:       DefaultMaxTurns,
		policyFn:       policy.Default,
		tokenCounter:   session.EstimateTokens,
		repeatFailures: make(map[string]int),
	}
	for _, opt := range opts {
		opt(e)
	}
	return e
}

// Run 执行一次任务：用户消息进日志，之后每一轮都从日志派生上下文。
// 会话可以续跑——已写下的事件不重写，轮次接着编号。
//
// 结束原因写进 session/end：model_stopped / max_turns / error / budget。
// 三闸（轮数、token、墙钟）各自回答一个「为什么停」，不合并成一个通用超时。
func (e *AgentEngine) Run(ctx context.Context, sess *session.Session, userMessage string, reporter Reporter) (runErr error) {
	log.Printf("[Engine] 唤醒会话 [%s]，锁定工作区: %s\n", sess.ID, sess.WorkDir)

	// 墙钟闸用 context 表达：到点后正在跑的模型调用与工具一起被取消，
	// 不会出现「预算已耗尽但仍在执行命令」的窗口。
	if e.maxDuration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, e.maxDuration, errDuration)
		defer cancel()
	}

	start := time.Now()
	run := session.RunOutcome{ID: e.identity(), Verification: session.NotApplicable}
	if e.verify != nil {
		run.Verification = session.Unverifiable
	}
	runErr = e.run(ctx, sess, userMessage, reporter, &run)
	reason, status, detail := outcome(ctx, runErr)
	run.Interval, run.Status, run.Reason = elapsed(start), status, detail
	_, writeErr := sess.AppendRunEnd(reason, &run)
	if writeErr != nil {
		return errors.Join(runErr, writeErr)
	}
	return runErr
}

func (e *AgentEngine) run(ctx context.Context, sess *session.Session, userMessage string, reporter Reporter, run *session.RunOutcome) error {
	systemMsg := ctxpkg.Compose(business.State{WorkDir: sess.WorkDir}, e.promptLayers)
	if err := sess.AppendSystemPrompt(systemMsg.Content); err != nil {
		return err
	}

	lastTurn, err := sess.LastTurn()
	if err != nil {
		return err
	}

	for used := 1; ; used++ {
		budget, spentErr := e.budgetSpent(ctx, sess)
		if spentErr != nil {
			return spentErr
		}
		if budget != "" {
			log.Printf("[Engine] ⛔️ %s，任务中止\n", budget)
			return fmt.Errorf("%w：%s", ErrBudgetExceeded, budget)
		}

		if used > e.maxTurns {
			log.Printf("[Engine] ⛔️ 已达轮数上限 %d，任务中止\n", e.maxTurns)
			return fmt.Errorf("%w（%d 轮），任务未完成已中止", ErrMaxTurnsExceeded, e.maxTurns)
		}

		if ctx.Err() != nil {
			return errors.Join(ctx.Err(), context.Cause(ctx))
		}
		turn := lastTurn + used
		if used == 1 {
			config := &session.RunConfig{Model: e.model, Thinking: e.EnableThinking, MaxTurns: e.maxTurns, MaxTokens: e.maxTokens, MaxDurationNS: int64(e.maxDuration), Compact: e.compactPolicy}
			err = sess.StartRun(turn, e.promptLayers.SkillBindings, run.ID, config)
		} else {
			err = sess.AppendTurnStart(turn)
		}
		if err != nil {
			return err
		}
		// 用户消息属于第一轮：续跑时它是这一次任务的新输入，不是历史的开头。
		// 空 prompt 表示这是一次「只排空 inbox」的运行（末轮后到达的消息），不写空消息。
		if used == 1 && userMessage != "" {
			if err := sess.AppendUserMessage(userMessage); err != nil {
				return err
			}
		}
		// 运行期间到达的消息在轮边界排空，作为 user/message 落盘——下一轮派生即带上（I1）。
		if e.inbox != nil {
			for _, m := range e.inbox.Drain() {
				if err := sess.AppendUserMessage(m); err != nil {
					return err
				}
			}
		}
		finished, err := e.runTurn(ctx, sess, reporter, turn, run)
		if err != nil {
			// 预算到点会把当前轮取消，报上来的错误是「被取消」；真正的原因是预算，
			// 结束原因要按预算写，否则一次可控的中止会被归成崩溃。
			if budget, spentErr := e.budgetSpent(ctx, sess); spentErr == nil && budget != "" {
				log.Printf("[Engine] ⛔️ %s，任务中止\n", budget)
				return fmt.Errorf("%w：%s；最后一轮失败于 %w", ErrBudgetExceeded, budget, err)
			}
			return err
		}
		if finished {
			return nil
		}
	}
}

// runTurn 执行一轮「派生上下文 → 推理 → 执行工具 → 记录」。
// finished 为 true 表示模型本轮没有再请求工具，主循环可以结束。
func (e *AgentEngine) runTurn(
	ctx context.Context,
	sess *session.Session,
	reporter Reporter,
	turn int,
	run *session.RunOutcome,
) (finished bool, err error) {
	derive := session.DeriveOptions{IncludeSystemPrompt: true, MaxMessages: historyWindow, RestoreTask: true}
	contextHistory, _, err := e.compact(ctx, sess, derive, turn)
	if err != nil {
		return false, err
	}

	var thinkingUsage *schema.Usage
	var models []session.ModelObservation

	// Phase 1: Thinking
	if e.EnableThinking {
		if reporter != nil {
			reporter.OnThinking(ctx)
		}

		thinkResp, obs, thinkErr := e.measure(e.provider, turn, session.PhaseThinking, false, func() (*schema.Message, error) { return e.provider.Generate(ctx, contextHistory, nil) })
		models = append(models, obs)

		if thinkErr != nil {
			return false, e.failTurn(ctx, sess, turn, session.PhaseThinking, thinkErr, models...)
		}
		thinkingUsage, err = mergeUsage(nil, thinkResp.Usage)
		if err != nil {
			return false, e.failTurn(ctx, sess, turn, session.PhaseThinking, err, models...)
		}
		if thinkResp.Content != "" {
			// 思考内容同样进入下一轮请求，因此要单独落一条事件；
			// 用量统一记在行动消息上，避免同一次调用被算两次。
			recorded := *thinkResp
			recorded.Usage = nil
			if err := sess.AppendAssistantMessage(recorded, session.PhaseThinking, models...); err != nil {
				return false, err
			}
			models = nil
			// 落盘成功后才上报思考正文；通道没实现 ThoughtReporter（或为 nil）就不报。
			if tr, ok := reporter.(ThoughtReporter); ok {
				tr.OnThought(ctx, thinkResp.Content)
			}
			// 思考消息已经进了日志，行动请求必须带上它——重新派生即可。
			derive.RequestAction = true
			if contextHistory, err = sess.Messages(derive); err != nil {
				return false, err
			}
		}
	}

	// Phase 2: Action
	availableTools := e.registry.GetAvailableTools()
	repairing := run.Checks > 0
	if repairing {
		availableTools = nil
	}

	// 流式路径：provider 支持 Streaming 且 reporter 渲染 chunk 时边生成边显示。
	// 事件日志不受影响——流结束后整条消息照常 AppendAssistantMessage 落盘（I1）。
	sp, canStream := e.provider.(provider.StreamingProvider)
	cr, render := reporter.(ChunkReporter)
	streamed := canStream && render && reporter != nil && e.verify == nil
	actionResp, obs, callErr := e.measure(e.provider, turn, session.PhaseAction, streamed, func() (*schema.Message, error) {
		if streamed {
			return sp.GenerateStream(ctx, contextHistory, availableTools, func(text string) { cr.OnChunk(ctx, text) })
		}
		return e.provider.Generate(ctx, contextHistory, availableTools)
	})
	models = append(models, obs)
	if callErr != nil {
		return false, e.failTurn(ctx, sess, turn, session.PhaseAction, callErr, models...)
	}
	actionResp.Usage, err = mergeUsage(actionResp.Usage, thinkingUsage)
	if err != nil {
		return false, e.failTurn(ctx, sess, turn, session.PhaseAction, err, models...)
	}

	if err := sess.AppendAssistantMessage(*actionResp, session.PhaseAction, models...); err != nil {
		return false, err
	}

	if e.verify != nil && len(actionResp.ToolCalls) == 0 {
		finished, err := e.checkAnswer(ctx, sess, turn, run, actionResp.Content)
		if err == nil && finished && reporter != nil && actionResp.Content != "" {
			reporter.OnMessage(ctx, actionResp.Content)
		}
		return finished, err
	}
	// 流式时 chunk 已经全部渲染过，OnMessage 再整段输出就是重播。
	if actionResp.Content != "" && reporter != nil && !streamed && !repairing {
		reporter.OnMessage(ctx, actionResp.Content)
	}

	if len(actionResp.ToolCalls) == 0 {
		return true, e.endTurn(sess, turn, session.ReasonModelStopped)
	}

	var (
		wg       sync.WaitGroup
		appendMu sync.Mutex
		appendEr error
	)

	record := func(res schema.ToolResult, name string, obs session.ToolObservation) {
		appendMu.Lock()
		defer appendMu.Unlock()
		if appendEr != nil {
			return
		}
		appendEr = sess.AppendMeasuredTool(res, name, obs.DurationMS, &obs)
	}

	recordPolicy := func(callID string, v policy.Verdict) {
		appendMu.Lock()
		defer appendMu.Unlock()
		if appendEr != nil {
			return
		}
		appendEr = sess.AppendPolicyDecision(callID, string(v.Decision), v.Reason)
	}

	for index, toolCall := range actionResp.ToolCalls {
		wg.Add(1)

		go func(call schema.ToolCall) {
			defer wg.Done()

			if reporter != nil {
				reporter.OnToolCall(ctx, call.Name, string(call.Arguments))
			}

			// 策略判定在执行之前：拒绝的调用不会碰到工具实现，也不会产生副作用。
			verdict := policy.Verdict{Decision: policy.Deny, Reason: "验证修复轮禁止调用工具"}
			if !repairing {
				verdict = e.decide(ctx, call)
			}
			recordPolicy(call.ID, verdict)

			// 此时，传给 Registry 的 ctx 是带有当前 Turn 的上下文。
			// 并且由于是并发执行，多个工具的 Span 会平行地挂在 Turn 节点下！
			started := time.Now()
			children := &session.Calls{}
			result := deniedResult(call.ID, verdict)
			if verdict.Decision == policy.Allow {
				result = e.registry.Execute(context.WithValue(ctx, childKey{}, children), call)
			}
			obs := observeTool(started, turn, fmt.Sprintf("%d.%d", turn, index+1), e.registry, call.Name, result)
			if result.IsError {
				// Only the registry knows whether middleware stopped dispatch. A
				// custom registry without evidence gets the conservative fallback.
				obs.EffectUnknown = result.EffectUnknown
				if verdict.Decision != policy.Allow {
					obs.EffectUnknown = new(bool)
				}
			}
			if len(children.Models)+len(children.Tools) > 0 {
				obs.Children = children
			}

			// 同参连续失败计数：真实执行失败累加，成功清零；策略拒绝不算执行，不计。
			// decide 下一轮读它，同参失败达到阈值即拒，理由走 policy/decision 而不是注入发言。
			if verdict.Decision == policy.Allow {
				fp := fingerprint(call.Name, call.Arguments)
				e.repeatMu.Lock()
				if result.IsError {
					e.repeatFailures[fp]++
				} else {
					delete(e.repeatFailures, fp)
				}
				e.repeatMu.Unlock()
			}

			// 落盘的就是回给模型的原文：派生不能凭空加工内容（I1）。
			record(result, call.Name, obs)

			if reporter != nil {
				displayOutput := result.Output
				if len(displayOutput) > 200 {
					displayOutput = displayOutput[:200] + "... (已截断)"
				}
				reporter.OnToolResult(ctx, call.Name, displayOutput, result.IsError)
			}
		}(toolCall)
	}

	wg.Wait()
	if appendEr != nil {
		return false, appendEr
	}

	if repairing {
		return false, errors.Join(fmt.Errorf("%w：修复轮禁止调用工具", ErrVerification), e.endTurn(sess, turn, session.ReasonError))
	}
	return false, e.endTurn(sess, turn, session.ReasonContinue)
}

// summarize 是 session.Summarizer 的实现：调一次模型把被丢弃的旧对话压成摘要。
// 摘要模型优先用 summaryProvider（廉价专用模型），未装配时用主 provider。
// 失败返回错误，由 CompactIfNeeded 降级为纯丢弃——摘要失败不能让任务崩。
func (e *AgentEngine) summarize(ctx context.Context, msgs []schema.Message) (string, error) {
	return e.summarizeMeasured(ctx, msgs, 0, new(session.ModelObservation))
}

func (e *AgentEngine) summarizeMeasured(ctx context.Context, msgs []schema.Message, turn int, obs *session.ModelObservation) (string, error) {
	if len(msgs) == 0 {
		return "", nil
	}
	p := e.provider
	if e.summaryProvider != nil {
		p = e.summaryProvider
	}
	input := session.SummaryMessages(summarySystemPrompt, renderForSummary(msgs))
	resp, m, err := e.measure(p, turn, "summary", false, func() (*schema.Message, error) { return p.Generate(ctx, input, nil) })
	*obs = m
	if err != nil {
		return "", err
	}
	return resp.Content, nil
}

// renderForSummary 把旧对话渲染成纯文本，作为摘要器的输入。
// 它只读派生出的消息，不构造任务对话——模型可见的任务输入仍只由 DeriveMessages 产出。
func renderForSummary(msgs []schema.Message) string {
	var b strings.Builder
	for _, m := range msgs {
		switch {
		case m.ToolCallID != "":
			b.WriteString("[工具结果] " + m.Content + "\n")
		case m.Role == schema.RoleAssistant:
			if m.Content != "" {
				b.WriteString("[助手] " + m.Content + "\n")
			}
			for _, c := range m.ToolCalls {
				b.WriteString("[调用] " + c.Name + " " + string(c.Arguments) + "\n")
			}
		case m.Role == schema.RoleUser:
			b.WriteString("[用户] " + m.Content + "\n")
		}
	}
	return b.String()
}

// decide 执行一次策略判定。
//
// 非法取值按拒绝处理（策略实现的 bug）。Ask 需要审批通道：装配了 Approver 就交给它
// 决定放行或拒绝，未装配则按拒绝——在通道接入前放行等于跳过审批。放行后统一再查
// 同参连续失败计数：达到阈值说明模型在对同一失败参数空转，内核直接拒绝，理由走
// policy/decision。
func (e *AgentEngine) decide(ctx context.Context, call schema.ToolCall) policy.Verdict {
	spec, known := e.registry.Spec(call.Name)
	verdict := e.policyFn(ctx, policy.Call{
		ID:         call.ID,
		Tool:       call.Name,
		SideEffect: spec.SideEffect,
		Known:      known,
		Arguments:  call.Arguments,
	})
	switch verdict.Decision {
	case policy.Allow, policy.Deny:
	case policy.Ask:
		if e.approver == nil {
			return policy.Verdict{
				Decision: policy.Deny,
				Reason:   "需要人工审批，当前入口没有审批通道：" + verdict.Reason,
			}
		}
		allowed, reply := e.approver(ctx, policy.Call{
			ID:         call.ID,
			Tool:       call.Name,
			SideEffect: spec.SideEffect,
			Known:      known,
			Arguments:  call.Arguments,
		}, verdict.Reason)
		if !allowed {
			return policy.Verdict{
				Decision: policy.Deny,
				Reason:   "人工审批拒绝：" + reply,
			}
		}
		// 审批放行：继续走下面的重复失败等内核检查。
		verdict.Decision = policy.Allow
		verdict.Reason = "人工审批放行：" + reply
	default:
		return policy.Verdict{
			Decision: policy.Deny,
			Reason:   fmt.Sprintf("策略返回了非法判定 %q，按拒绝处理", verdict.Decision),
		}
	}

	if verdict.Decision == policy.Allow {
		fp := fingerprint(call.Name, call.Arguments)
		e.repeatMu.Lock()
		failCount := e.repeatFailures[fp]
		e.repeatMu.Unlock()
		if failCount >= repeatFailureThreshold {
			return policy.Verdict{
				Decision: policy.Deny,
				Reason:   fmt.Sprintf("同参数已连续失败 %d 次，疑似死循环，内核拒绝重试", failCount),
			}
		}
	}
	return verdict
}

// fingerprint 为「工具名 + 参数」算稳定指纹：只有同名且同参的连续失败才累计。
// 换一个参数就等于换了指纹，计数从零开始。
func fingerprint(toolName string, args []byte) string {
	h := md5.New()
	h.Write([]byte(toolName))
	h.Write(args)
	return hex.EncodeToString(h.Sum(nil))
}

// deniedResult 把拒绝理由变成回给模型的工具结果；放行时返回零值，由调用处执行工具。
func deniedResult(callID string, v policy.Verdict) schema.ToolResult {
	if v.Decision == policy.Allow {
		return schema.ToolResult{}
	}
	reason := v.Reason
	if reason == "" {
		reason = "策略未给出理由"
	}
	return schema.ToolResult{
		ToolCallID: callID,
		Output:     "执行被策略拒绝：" + reason,
		IsError:    true,
		ErrorKind:  errkind.Denied,
	}
}

// failTurn 记录一次失败的模型调用并结束本轮。
// 失败由预算到点造成时，turn/end 写 budget 而不是 error：同一个事实只有一种解释。
func (e *AgentEngine) failTurn(ctx context.Context, sess *session.Session, turn int, phase string, cause error, models ...session.ModelObservation) error {
	kind := errkind.Of(cause)
	if !kind.Valid() {
		kind = errkind.Internal
	}
	if err := sess.AppendAssistantError(turn, phase, kind, "模型调用失败", models...); err != nil {
		return err
	}
	reason := session.ReasonError
	budget, spentErr := e.budgetSpent(ctx, sess)
	if spentErr != nil {
		log.Printf("[Engine] 读取预算状态失败，本轮按普通错误收尾: %v\n", spentErr)
	}
	if budget != "" {
		reason = session.ReasonBudget
	}
	if err := e.endTurn(sess, turn, reason); err != nil {
		return err
	}
	return fmt.Errorf("%s 阶段失败: %w", phase, errors.Join(errModel, cause))
}

// budgetSpent 判断 token 或墙钟预算是否已耗尽。耗尽时返回可直接展示的原因，
// 未耗尽返回空串；读取用量失败如实返回，不当作未超支——那会让预算在日志损坏时静默失效。
func (e *AgentEngine) budgetSpent(ctx context.Context, sess *session.Session) (string, error) {
	if errors.Is(context.Cause(ctx), errDuration) {
		return fmt.Sprintf("墙钟预算 %s 已耗尽", e.maxDuration), nil
	}
	if e.maxTokens > 0 {
		usage, err := sess.Usage()
		if err != nil {
			return "", err
		}
		if used := usage.PromptTokens + usage.CompletionTokens; used >= e.maxTokens {
			return fmt.Sprintf("token 预算 %d 已用完（累计 %d）", e.maxTokens, used), nil
		}
	}
	return "", nil
}

// endTurn 写入 turn/end 并返回 nil，让调用处保持「记录失败才算失败」。
func (e *AgentEngine) endTurn(sess *session.Session, turn int, reason string) error {
	return sess.CheckpointTurn(turn, reason)
}

// mergeUsage 把思考与行动的用量合并到一条记录上。
func mergeUsage(a, b *schema.Usage) (*schema.Usage, error) {
	if a == nil && b == nil {
		return nil, nil
	}
	var total schema.Usage
	for _, u := range []*schema.Usage{a, b} {
		if u == nil {
			continue
		}
		if u.PromptTokens < 0 || u.CompletionTokens < 0 || u.PromptTokens > math.MaxInt-total.PromptTokens || u.CompletionTokens > math.MaxInt-total.CompletionTokens {
			return nil, errors.New("模型用量为负数或溢出")
		}
		total.PromptTokens += u.PromptTokens
		total.CompletionTokens += u.CompletionTokens
	}
	if total.CompletionTokens > math.MaxInt-total.PromptTokens {
		return nil, errors.New("模型总 token 用量溢出")
	}
	return &total, nil
}

// subagentSystemPrompt 是子智能体的系统提示：严厉要求它用工具探索，不许凭空捏造。
const subagentSystemPrompt = `你是一个专门负责深度探索的探路者 (Explorer Subagent)。
你的任务是根据主架构师的指令，在当前工作区内仔细阅读代码、查阅日志，搜集足够的信息。

【核心纪律】
1. 你必须、且只能依靠内置工具（如 bash 的 find/grep，或 read_file）去寻找答案。绝对不允许凭空捏造或猜测！
2. 如果你没有找到确切的答案，你必须继续使用工具深入搜索。
3. 当且仅当你找到了确切的线索后，停止调用工具，直接输出一段纯文本作为你的终极汇报。主架构师会根据你的汇报来做下一步决策。`

// RunSub 是专为 Subagent 拉起的一次性受限循环。
// 它是独立会话：上下文写进自己的事件日志、由 DeriveMessages 派生，而不是在内存里另拼
// 消息序列——子智能体的模型输入同样可从日志重建（I1/I2）。Reporter 透传进来并打上标记，
// 让终端能看到子智能体的工作轨迹。
func (e *AgentEngine) RunSub(ctx context.Context, taskPrompt string, readOnlyRegistry tools.Registry, reporter any) (string, error) {
	r, _ := reporter.(Reporter)
	child, _ := ctx.Value(childKey{}).(*session.Calls)
	if child == nil {
		child = &session.Calls{}
	}

	logDir, err := os.MkdirTemp("", "claw-sub-")
	if err != nil {
		return "", fmt.Errorf("创建子会话目录失败: %w", err)
	}
	defer os.RemoveAll(logDir)

	subID := fmt.Sprintf("sub-%d", time.Now().UnixNano())
	sess, err := session.Start(filepath.Join(logDir, subID+".jsonl"), subID, ".", "subagent")
	if err != nil {
		return "", fmt.Errorf("创建子会话失败: %w", err)
	}
	defer sess.Close()

	if err := sess.AppendSystemPrompt(subagentSystemPrompt); err != nil {
		return "", err
	}

	// 限制子智能体最多只能跑 10 个 Turn，防止它自己卡死。
	const maxSubTurns = 10
	derive := session.DeriveOptions{IncludeSystemPrompt: true, MaxMessages: historyWindow}

	for turn := 1; turn <= maxSubTurns; turn++ {
		if err := sess.AppendTurnStart(turn); err != nil {
			return "", err
		}
		// 子任务要求急速响应，强制关闭主体的慢思考。
		if turn == 1 {
			if err := sess.AppendUserMessage(taskPrompt); err != nil {
				return "", err
			}
		}

		var summary session.ModelObservation
		msgs, _, err := sess.CompactMeasured(ctx, derive, e.compactPolicy, func(ctx context.Context, in []schema.Message) (string, error) {
			return e.summarizeMeasured(ctx, in, turn, &summary)
		}, e.tokenCounter, &summary)
		if summary.Phase != "" {
			child.Models = append(child.Models, summary)
		}
		if err != nil {
			return "", err
		}

		// 子智能体仅能获取传入的只读工具注册表。
		actionResp, obs, err := e.measure(e.provider, turn, session.PhaseAction, false, func() (*schema.Message, error) {
			return e.provider.Generate(ctx, msgs, readOnlyRegistry.GetAvailableTools())
		})
		child.Models = append(child.Models, obs)
		if err != nil {
			return "", fmt.Errorf("子智能体推理失败: %w", err)
		}
		if err := sess.AppendAssistantMessage(*actionResp, session.PhaseAction); err != nil {
			return "", err
		}

		// 子智能体一旦不调用工具了，说明它做好了总结汇报：剥离内容返回上层。
		if len(actionResp.ToolCalls) == 0 {
			if err := sess.AppendTurnEnd(turn, session.ReasonModelStopped); err != nil {
				return "", err
			}
			return actionResp.Content, nil
		}

		type subResult struct {
			res  schema.ToolResult
			name string
			obs  session.ToolObservation
		}
		results := make([]subResult, len(actionResp.ToolCalls))
		var wg sync.WaitGroup
		for i, call := range actionResp.ToolCalls {
			wg.Add(1)
			go func(idx int, c schema.ToolCall) {
				defer wg.Done()
				if r != nil {
					r.OnToolCall(ctx, "[Subagent] "+c.Name, string(c.Arguments))
				}
				started := time.Now()
				out := readOnlyRegistry.Execute(ctx, c)
				results[idx] = subResult{
					res: schema.ToolResult{
						ToolCallID: out.ToolCallID,
						Output:     out.Output,
						IsError:    out.IsError,
						ErrorKind:  out.ErrorKind,
					},
					name: c.Name,
					obs:  observeTool(started, turn, fmt.Sprintf("%d.%d", turn, idx+1), readOnlyRegistry, c.Name, out),
				}
				if r != nil {
					display := out.Output
					if len(display) > 200 {
						display = display[:200] + "... (已截断)"
					}
					r.OnToolResult(ctx, "[Subagent] "+c.Name, display, out.IsError)
				}
			}(i, call)
		}
		wg.Wait()

		for _, sr := range results {
			child.Tools = append(child.Tools, sr.obs)
			if err := sess.AppendToolResult(sr.res, sr.name, sr.obs.DurationMS); err != nil {
				return "", err
			}
		}
		if err := sess.AppendTurnEnd(turn, session.ReasonContinue); err != nil {
			return "", err
		}
	}

	return "", fmt.Errorf("子智能体探索过于深入，超过 %d 轮被强制召回，请主 Agent 给它更明确的指令", maxSubTurns)
}
