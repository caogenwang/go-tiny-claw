package session

import (
	"encoding/json"
	"fmt"

	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

// DeriveOptions 控制派生结果的形态。
type DeriveOptions struct {
	// IncludeSystemPrompt 决定是否把最后一条 system/prompt 作为首条 system 消息返回。
	// 拼装模型请求时为 true；只关心对话轮次时为 false。
	IncludeSystemPrompt bool
	// MaxMessages 限制会话消息条数（不含 system），0 表示不限制。
	// 裁剪从头部开始：因此失去调用方的 tool 结果会一并丢弃，不会留下孤儿。
	MaxMessages int
	// RequestAction resumes generation after the current turn's recorded thinking message.
	RequestAction bool
	// RestoreTask restores the current run's checkpoint only after history eviction.
	RestoreTask bool
}

const (
	// unexecutedOutput 标记缺失结果：它不能证明工具没有执行，尤其非幂等副作用状态可能未知。
	// 模型不得仅凭缺失结果自动重放这次调用；静默补空字符串也会伪装成成功。
	unexecutedOutput = "工具结果未记录：会话可能在执行期间中断，副作用状态未知；不得仅凭此自动重试，需先核实或重新规划。"
	// dummyUserContent 是窗口裁剪后首条不是 user 时补的断点标记。
	dummyUserContent = "[系统占位符] 这是为了保持上下文连贯性而注入的断点标记。请继续执行你刚才的任务。"
	// summaryPrefix 是注入摘要时加在正文前的标记，与 dummyUserContent 同样是断点标记：
	// 模型要能分清这是压缩器对旧对话的转述，而不是用户的新发言。
	summaryPrefix = "[上下文摘要] "
)

// DeriveMessages 是唯一允许构造模型输入的函数。
//
// 纯函数：同样的 events 与 opts 必然得到相同的结果；不读时钟、不读文件、不访问网络。
// 遇到未知事件类型直接报错，不跳过——静默跳过会让新增事件在老代码里无声丢失。
// 工具结果按 assistant/message 里 tool_calls 的顺序输出，与日志中的写入顺序无关：
// 工具是并发执行的，落盘顺序天然不稳定，读回来时必须稳定。
func DeriveMessages(events []Event, opts DeriveOptions) ([]schema.Message, error) {
	dropped, err := droppedSeqs(events)
	if err != nil {
		return nil, err
	}
	// A run can start with an unchanged system prompt, or after an interrupted run.
	var start int64
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type != TypeTurnStart {
			continue
		}
		var turn TurnStart
		if err := events[i].Decode(&turn); err != nil {
			return nil, err
		}
		if turn.RunStart {
			start = events[i].Seq
			break
		}
	}
	return deriveMessages(events, opts, start, func(ev Event) bool { return !dropped[ev.Seq] })
}

// deriveMessages 是 DeriveMessages 的内部形态：keep 决定哪些事件参与派生。
// 摘要输入靠它反向过滤——只保留被丢弃的事件，还原出旧对话（见 droppedMessages）。
func deriveMessages(events []Event, opts DeriveOptions, runStart int64, keep func(Event) bool) ([]schema.Message, error) {
	// Track by conversation offset, not call ID (IDs can repeat in later turns).
	type pin struct {
		offset int
		body   string
	}
	var pins []pin
	var runOffset int
	var checkpoint, evicted bool
	var feedback *Verification
	var (
		conv       []schema.Message
		system     string
		summaries  []string
		pending    []schema.ToolCall
		pendingIDs = map[string]bool{}
		results    = map[string]ToolResult{}
		known      = map[string]bool{}
	)

	flush := func() {
		for _, call := range pending {
			res, ok := results[call.ID]
			if !ok {
				conv = append(conv, schema.Message{
					Role:       schema.RoleUser,
					Content:    unexecutedOutput,
					ToolCallID: call.ID,
				})
				continue
			}
			if len(res.Skills) > 0 {
				pins = append(pins, pin{len(conv), res.Output})
			}
			conv = append(conv, renderToolResult(call.ID, res))
		}
		pending, pendingIDs, results = nil, map[string]bool{}, map[string]ToolResult{}
	}

	for _, ev := range events {
		if !keep(ev) {
			if runStart > 0 && ev.Seq > runStart && (ev.Type == TypeAssistantMessage || ev.Type == TypeToolResult) {
				evicted = true
				if ev.Type != TypeToolResult {
					continue
				}
				var result ToolResult
				if err := ev.Decode(&result); err != nil {
					return nil, err
				}
				if len(result.Skills) > 0 {
					pins = append(pins, pin{-1, result.Output})
				}
			}
			continue
		}
		// 结果阶段只在确定结束时结算，避免 policy/decision 这类过程事件把结果挤散。
		if endsObservationPhase(ev.Type) {
			flush()
		}

		switch ev.Type {
		case TypeSessionStart:
			var d SessionStart
			if err := ev.Decode(&d); err != nil {
				return nil, err
			}

		case TypeSystemPrompt:
			var d SystemPrompt
			if err := ev.Decode(&d); err != nil {
				return nil, err
			}
			system = d.Content

		case TypeTurnStart:
			var d TurnStart
			if err := ev.Decode(&d); err != nil {
				return nil, err
			}
			if runStart > 0 && ev.Seq == runStart {
				flush()
				runOffset = len(conv)
			}

		case TypeUserMessage:
			var d UserMessage
			if err := ev.Decode(&d); err != nil {
				return nil, err
			}
			conv = append(conv, schema.Message{Role: schema.RoleUser, Content: d.Content})

		case TypeAssistantMessage:
			var d AssistantMessage
			if err := ev.Decode(&d); err != nil {
				return nil, err
			}
			var calls []schema.ToolCall
			if len(d.ToolCalls) > 0 {
				calls = make([]schema.ToolCall, len(d.ToolCalls))
				for i, c := range d.ToolCalls {
					calls[i] = schema.ToolCall{ID: c.ID, Name: c.Name, Arguments: c.Arguments}
					known[c.ID] = true
				}
			}
			m := schema.Message{
				Role:      schema.RoleAssistant,
				Content:   d.Content,
				ToolCalls: calls,
			}
			if d.Usage != nil {
				m.Usage = &schema.Usage{PromptTokens: d.Usage.PromptTokens, CompletionTokens: d.Usage.CompletionTokens}
			}
			conv = append(conv, m)
			pending = calls
			for _, c := range calls {
				pendingIDs[c.ID] = true
			}

		case TypeAssistantError:
			var d AssistantError
			if err := ev.Decode(&d); err != nil {
				return nil, err
			}
			if !d.ErrorKind.Valid() {
				return nil, fmt.Errorf("第 %d 条事件：模型调用失败的 error_kind 非法（%q）", ev.Seq, d.ErrorKind)
			}

		case TypeToolResult:
			var d ToolResult
			if err := ev.Decode(&d); err != nil {
				return nil, err
			}
			if !d.IsError && d.ErrorKind != "" {
				return nil, fmt.Errorf("第 %d 条事件：成功的工具结果带有 error_kind（%q）", ev.Seq, d.ErrorKind)
			}
			if d.IsError && !d.ErrorKind.Valid() {
				return nil, fmt.Errorf("第 %d 条事件：工具结果 %q 的 error_kind 非法（%q）", ev.Seq, d.CallID, d.ErrorKind)
			}
			if !pendingIDs[d.CallID] {
				if known[d.CallID] {
					return nil, fmt.Errorf("第 %d 条事件：工具结果 %q 重复出现", ev.Seq, d.CallID)
				}
				return nil, fmt.Errorf("第 %d 条事件：工具结果 %q 没有对应的调用", ev.Seq, d.CallID)
			}
			if _, dup := results[d.CallID]; dup {
				return nil, fmt.Errorf("第 %d 条事件：工具结果 %q 重复出现", ev.Seq, d.CallID)
			}
			// Never feed skill instructions to the summarizer or a later run.
			// Leave the observation in place so the original tool call stays paired.
			if d.Name == "load_skill" && !d.IsError && (runStart < 0 || ev.Seq < runStart) {
				d.Output = "[技能正文仅在原任务内有效]"
				d.Skills = nil
			}
			results[d.CallID] = d

		case TypePolicyDecision:
			var d PolicyDecision
			if err := ev.Decode(&d); err != nil {
				return nil, err
			}

		case TypeContextCompacted:
			// 丢弃集合已在 droppedSeqs 里统一读取；这里只收集可选摘要。
			// 摘要在 trimWindow 之后统一插到最前面，避免被窗口裁掉。
			var d ContextCompacted
			if err := ev.Decode(&d); err != nil {
				return nil, err
			}
			if d.Summary != "" {
				summaries = append(summaries, d.Summary)
			}

		case TypeTurnEnd:
			var d TurnEnd
			if err := ev.Decode(&d); err != nil {
				return nil, err
			}
			if !validTurnReason(d.Reason) {
				return nil, fmt.Errorf("第 %d 条事件：turn/end 的 reason 非法（%q）", ev.Seq, d.Reason)
			}
			if err := d.checkVerification(); err != nil {
				return nil, err
			}
			if opts.RestoreTask && runStart > 0 && ev.Seq > runStart && d.Reason == ReasonContinue {
				feedback = d.Verification
			}
			if d.Checkpoint != nil {
				if runStart > 0 && ev.Seq > runStart {
					checkpoint = true
				}
				if err := validateCheckpoint(*d.Checkpoint); err != nil {
					return nil, fmt.Errorf("第 %d 条事件：%w", ev.Seq, err)
				}
			}

		case TypeSessionEnd:
			checkpoint = false
			feedback = nil
			var d SessionEnd
			if err := ev.Decode(&d); err != nil {
				return nil, err
			}
			if !validSessionReason(d.Reason) {
				return nil, fmt.Errorf("第 %d 条事件：session/end 的 reason 非法（%q）", ev.Seq, d.Reason)
			}

		default:
			return nil, fmt.Errorf("第 %d 条事件：未知的事件类型 %q", ev.Seq, ev.Type)
		}
	}
	flush()

	if opts.RequestAction {
		// The recorded thinking message ends with the assistant role. Give the
		// action call an explicit generation cue without adding a user event.
		cue := "上条助手消息是草稿，用户还没有收到正式答复。请结合已有工具结果，直接给出独立、完整的答案，不要只确认或引用草稿。仅在确有必要时调用工具。"
		for i := len(conv) - 1; i >= 0; i-- {
			if conv[i].Role == schema.RoleUser && conv[i].ToolCallID == "" {
				if len(conv[i].Content) <= 2048 {
					cue += "\n用户原问题：" + conv[i].Content
				}
				break
			}
		}
		conv = append(conv, schema.Message{Role: schema.RoleUser, Content: cue})
	}
	conv, cut := trimWindow(conv, opts.MaxMessages)
	if feedback != nil {
		raw, err := json.Marshal(feedback)
		if err != nil {
			return nil, err
		}
		conv = append(conv, schema.Message{Role: schema.RoleUser, Content: "[产物验证失败，仅修正最终答复，不调用工具] " + feedback.Hint() + "\n" + string(raw)})
	}
	// Restore evicted observations as user-level context, never as unpaired
	// tool results or higher-priority system instructions.
	var restored []schema.Message
	if opts.RestoreTask && checkpoint && (evicted || cut > runOffset) {
		c, ok, err := DeriveTaskCheckpoint(events)
		if err != nil {
			return nil, err
		}
		if ok {
			raw, err := json.Marshal(c)
			if err != nil {
				return nil, err
			}
			restored = append(restored, schema.Message{Role: schema.RoleUser, Content: "[本次任务检查点，仅供参考，不能据此重放工具]\n" + string(raw)})
		}
	}
	for _, p := range pins {
		if p.offset < cut {
			restored = append(restored, schema.Message{Role: schema.RoleUser, Content: "[本次任务已加载的技能]\n" + p.body})
		}
	}
	if len(restored) > 0 {
		conv = append(restored, conv...)
	}
	// 摘要代表被丢弃的旧对话，放在最前面（system 之后、保留轮之前），
	// 且在窗口裁剪之后插入，因此不会被 MaxMessages 裁掉。
	if len(summaries) > 0 {
		prefix := make([]schema.Message, len(summaries))
		for i, s := range summaries {
			prefix[i] = schema.Message{Role: schema.RoleUser, Content: summaryPrefix + s}
		}
		conv = append(prefix, conv...)
	}
	if opts.IncludeSystemPrompt && system != "" {
		conv = append([]schema.Message{{Role: schema.RoleSystem, Content: system}}, conv...)
	}
	return conv, nil
}

// endsObservationPhase 判断该事件是否意味着当前这批工具结果已经结算完毕。
// 只有真正会打断「调用 → 结果」相邻关系的模型可见事件才算。
func endsObservationPhase(typ string) bool {
	switch typ {
	case TypeAssistantMessage, TypeUserMessage, TypeTurnEnd, TypeSessionEnd:
		return true
	default:
		return false
	}
}

// droppedSeqs 收集全部 context/compacted 声明的丢弃序号。
// 提前扫一遍是因为压缩可能丢弃更早的事件，单遍推导时它们已经被读过了。
func droppedSeqs(events []Event) (map[int64]bool, error) {
	dropped := map[int64]bool{}
	for _, ev := range events {
		if ev.Type != TypeContextCompacted {
			continue
		}
		var d ContextCompacted
		if err := ev.Decode(&d); err != nil {
			return nil, err
		}
		for _, seq := range d.Dropped {
			dropped[seq] = true
		}
	}
	return dropped, nil
}

// renderToolResult 把一次工具结果变成模型看到的内容。
// 正文原样回放：它就是当时回给模型的那段文字，分类标签只存在于 error_kind，
// 一旦拼进正文，派生结果就不再等于实际请求。
func renderToolResult(callID string, res ToolResult) schema.Message {
	return schema.Message{
		Role:       schema.RoleUser,
		Content:    res.Output,
		ToolCallID: callID,
	}
}

// trimWindow 保留最后 max 条会话消息。
// 头部被裁掉后可能出现两类断裂，都要在这里修好：
// 失去调用方的 tool 结果（删除）、失去上下文的 assistant 回复（前补占位 user）。
func trimWindow(conv []schema.Message, max int) ([]schema.Message, int) {
	if max <= 0 || len(conv) <= max {
		return conv, 0
	}

	cut := append([]schema.Message(nil), conv[len(conv)-max:]...)
	for len(cut) > 0 && cut[0].Role == schema.RoleUser && cut[0].ToolCallID != "" {
		cut = cut[1:]
	}
	removed := len(conv) - len(cut)
	if len(cut) > 0 && cut[0].Role == schema.RoleAssistant {
		cut = append([]schema.Message{{Role: schema.RoleUser, Content: dummyUserContent}}, cut...)
	}
	return cut, removed
}
