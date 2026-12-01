package session

import (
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

// EstimateTokens 估算一组消息的 token 数。没有 tokenizer，按字符近似（4 字符 ≈ 1 token）。
// 它只用于触发压缩与填写 context/compacted 的 before/after 指标，不参与正确性判定；
// 接入真实 tokenizer 后替换，事件的 dropped 列表不受影响。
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
// 压缩决策本身落盘成事件：重放时按 dropped 跳过，而不是重跑压缩，因此压缩后的消息
// 序列仍能从事件前缀逐字段重建（I1）。
func (s *Session) CompactIfNeeded(opts DeriveOptions, policy CompactPolicy) ([]schema.Message, bool, error) {
	events, err := Read(s.log.Path())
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
	before := EstimateTokens(msgs)
	if before <= policy.TriggerTokens {
		return msgs, false, nil
	}

	dropped := PlanDropped(events, policy.RetainTurns)
	if len(dropped) == 0 {
		return msgs, false, nil
	}
	after, err := deriveAfterDrop(events, opts, dropped)
	if err != nil {
		return nil, false, err
	}
	if err := s.append(TypeContextCompacted, ContextCompacted{
		BeforeTokens: before,
		AfterTokens:  EstimateTokens(after),
		Dropped:      dropped,
	}); err != nil {
		return nil, false, err
	}
	return after, true, nil
}

// deriveAfterDrop 模拟写一条 context/compacted 后重新派生，用于计算压缩后的消息与 token。
func deriveAfterDrop(events []Event, opts DeriveOptions, dropped []int64) ([]schema.Message, error) {
	payload, err := json.Marshal(ContextCompacted{Dropped: dropped})
	if err != nil {
		return nil, err
	}
	merged := append(append([]Event(nil), events...), Event{Type: TypeContextCompacted, Data: payload})
	return DeriveMessages(merged, opts)
}
