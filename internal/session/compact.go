package session

import (
	"context"
	"encoding/json"

	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

// CompactPolicy 描述何时、如何压缩上下文。
// TriggerTokens 是触发阈值（按 EstimateTokens 估算）；RetainTurns 是永不压缩的最近轮数。
// 任一为非正数即禁用压缩。
type CompactPolicy struct {
	TriggerTokens int
	RetainTurns   int
}

// Summarizer 把一段被丢弃的旧对话压成摘要。实现由引擎提供（它持有 provider），
// session 不直接依赖模型。返回空串表示不摘要，调用方降级为纯丢弃。
type Summarizer func(ctx context.Context, msgs []schema.Message) (string, error)

// TokenCounter 估算一组消息的 token 数，用于触发压缩与填写 context/compacted 的
// before/after 指标。默认实现 EstimateTokens 按字符近似；接入真实 tokenizer（如
// provider 侧的 BPE）时注入本函数即可，内核不依赖任何具体 tokenizer 实现（I6）。
type TokenCounter func(msgs []schema.Message) int

// SummaryMessages 构造摘要器元调用的输入：一条系统提示 + 一条渲染后的用户消息。
// 它属于会话派生的一部分——摘要器的输入同样只由本包构造，不在线程里另拼消息序列（I2）。
func SummaryMessages(system, rendered string) []schema.Message {
	return []schema.Message{
		{Role: schema.RoleSystem, Content: system},
		{Role: schema.RoleUser, Content: rendered},
	}
}

// EstimateTokens 是默认 TokenCounter：没有 tokenizer，按字符近似（4 字符 ≈ 1 token）。
// 它只用于触发压缩与填写 context/compacted 的 before/after 指标，不参与正确性判定；
// 接入真实 tokenizer 后通过 TokenCounter 注入替换，事件的 dropped 列表不受影响。
func EstimateTokens(msgs []schema.Message) int {
	total := 0
	for _, m := range msgs {
		total += (len(m.Content) + 3) / 4
		for _, c := range m.ToolCalls {
			total += (len(c.Name) + len(c.Arguments) + 3) / 4
		}
	}
	return total
}

// PlanDropped 决定压缩要丢弃哪些事件。只丢弃模型可见事件（assistant/message 与
// tool/result），投影事件（turn/*、policy/decision、system/prompt、session/*）永不丢弃。
// 丢弃单元是「轮」：保留最近 retainTurns 轮，更早的轮整体丢弃，保证 tool_calls 与其
// 结果一起消失，DeriveMessages 不会产生孤儿调用。
func PlanDropped(events []Event, retainTurns int) []int64 {
	if retainTurns <= 0 {
		return nil
	}
	maxTurn := 0
	for _, ev := range events {
		if ev.Type != TypeTurnStart {
			continue
		}
		var d TurnStart
		if err := ev.Decode(&d); err != nil {
			continue
		}
		if d.Turn > maxTurn {
			maxTurn = d.Turn
		}
	}
	keepFrom := maxTurn - retainTurns + 1
	if keepFrom <= 1 {
		return nil
	}

	var dropped []int64
	curTurn := 0
	for _, ev := range events {
		switch ev.Type {
		case TypeTurnStart:
			var d TurnStart
			if ev.Decode(&d) == nil {
				curTurn = d.Turn
			}
		case TypeAssistantMessage, TypeToolResult:
			if curTurn > 0 && curTurn < keepFrom {
				dropped = append(dropped, ev.Seq)
			}
		}
	}
	return dropped
}

// CompactIfNeeded 派生模型输入，并在估算 token 超过阈值时压缩：丢弃最早若干轮的模型
// 可见事件，写一条 context/compacted 事件。返回派生出的消息（压缩后或原样）以及是否
// 发生压缩。
//
// summarize 非 nil 时，先对被丢弃的旧对话调一次摘要：摘要写进 context/compacted.summary，
// 重放时作为一条消息注入，从而保住「早期仍然重要的事实」。摘要调用失败、返回空、或
// 摘要不比它替代的内容短，都退回纯丢弃（不带 summary）——压缩不能让上下文变大。
//
// 压缩决策本身落盘成事件：重放时按 dropped 跳过、按 summary 注入，而不是重跑压缩，
// 因此压缩后的消息序列仍能从事件前缀逐字段重建（I1）。
//
// counter 为 nil 时用 EstimateTokens；传入真实 tokenizer 的 TokenCounter 即按真实 token
// 计量触发阈值与 before/after，无需改动内核。
func (s *Session) CompactIfNeeded(ctx context.Context, opts DeriveOptions, policy CompactPolicy, summarize Summarizer, counter TokenCounter) ([]schema.Message, bool, error) {
	return s.CompactMeasured(ctx, opts, policy, summarize, counter, nil)
}

// CompactMeasured attaches the optional observation at the same prefix-checked append.
func (s *Session) CompactMeasured(ctx context.Context, opts DeriveOptions, policy CompactPolicy, summarize Summarizer, counter TokenCounter, model *ModelObservation) ([]schema.Message, bool, error) {
	if counter == nil {
		counter = EstimateTokens
	}
	events, err := s.Events(ctx)
	if err != nil {
		return nil, false, err
	}
	msgs, err := DeriveMessages(events, opts)
	if err != nil {
		return nil, false, err
	}
	if policy.TriggerTokens <= 0 || policy.RetainTurns <= 0 {
		return msgs, false, nil
	}
	before := counter(msgs)
	if before <= policy.TriggerTokens {
		return msgs, false, nil
	}

	dropped := PlanDropped(events, policy.RetainTurns)
	if len(dropped) == 0 {
		return msgs, false, nil
	}

	// 先算纯丢弃的结果：它既是降级路径，也是「摘要是否划算」的基准。
	after, err := deriveAfterDrop(events, opts, dropped, "")
	if err != nil {
		return nil, false, err
	}

	summary := ""
	if summarize != nil {
		// 摘要输入用不带窗口的 opts：要看到全部旧内容，而不是窗口内的最后几条。
		if droppedMsgs, derr := droppedMessages(events, dropped); derr == nil {
			if s, serr := summarize(ctx, droppedMsgs); serr == nil && s != "" {
				withSummary, werr := deriveAfterDrop(events, opts, dropped, s)
				// 只有摘要确实更短时才用它，否则纯丢弃更划算。
				if werr == nil && counter(withSummary) < before {
					after, summary = withSummary, s
				}
			}
		}
	}

	// The summary/decision was made against this exact committed prefix.
	// Do not apply it silently to a different history if another writer won.
	var prefix int64
	if len(events) > 0 {
		prefix = events[len(events)-1].Seq
	}
	s.mu.Lock()
	if model != nil && model.Phase == "" {
		model = nil
	}
	err = s.appendAtLocked(TypeContextCompacted, ContextCompacted{Model: model,
		BeforeTokens: before,
		AfterTokens:  counter(after),
		Dropped:      dropped,
		Summary:      summary,
	}, &prefix)
	s.mu.Unlock()
	if err != nil {
		return nil, false, err
	}
	return after, true, nil
}

// droppedMessages 只保留被丢弃的事件，还原出旧对话，作为摘要器的输入。
func droppedMessages(events []Event, dropped []int64) ([]schema.Message, error) {
	dropSet := make(map[int64]bool, len(dropped))
	for _, seq := range dropped {
		dropSet[seq] = true
	}
	// No active run in summarizer requests. Zero is reserved for legacy logs.
	return deriveMessages(events, DeriveOptions{}, -1, func(ev Event) bool { return dropSet[ev.Seq] })
}

// deriveAfterDrop 模拟写一条 context/compacted 后重新派生，用于计算压缩后的消息与 token。
func deriveAfterDrop(events []Event, opts DeriveOptions, dropped []int64, summary string) ([]schema.Message, error) {
	payload, err := json.Marshal(ContextCompacted{Dropped: dropped, Summary: summary})
	if err != nil {
		return nil, err
	}
	merged := append(append([]Event(nil), events...), Event{Seq: int64(len(events)) + 1, Type: TypeContextCompacted, Data: payload})
	return DeriveMessages(merged, opts)
}
