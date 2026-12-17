// Package observability 从事件日志派生 trace 与指标。
//
// 这里没有手工埋点：trace 与指标都是事件切片的纯函数，不读时钟、不读文件、不调模型。
// trace 文件只是这份派生产物的序列化，丢了可从日志重算（I8）。
package observability

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// Span 是链路追踪中的一个时间跨度和操作节点。
type Span struct {
	Runs       []RunMetrics           `json:"runs,omitempty"`
	Name       string                 `json:"name"`
	StartTime  time.Time              `json:"start_time"`
	EndTime    time.Time              `json:"end_time"`
	DurationMs int64                  `json:"duration_ms"`
	Attributes map[string]interface{} `json:"attributes,omitempty"`
	Children   []*Span                `json:"children,omitempty"`
}

// DeriveTrace 从事件日志派生一棵 Span 树：Session → Turn-N → LLM.* / Tool.*。
//
// 纯函数：只读事件，不读时钟、不写文件。各节点的时间区间这样得到：
//   - Session / Turn：起止事件的 TS；
//   - 新记录用实际调用区间；旧数据按以下规则回退。
//   - LLM 调用：本条 assistant 事件 TS 减去前一条事件 TS（模型调用紧接在前一条事件之后）；
//   - Tool 执行：tool/result 自带 duration_ms，区间为 [TS-duration, TS]。
func DeriveTrace(events []session.Event) *Span {
	root := &Span{Runs: DeriveRuns(events), Name: "Session", Attributes: map[string]interface{}{}}
	if len(events) == 0 {
		return root
	}
	root.StartTime = events[0].TS
	root.EndTime = events[len(events)-1].TS
	root.DurationMs = root.EndTime.Sub(root.StartTime).Milliseconds()

	var turn *Span
	var prevTS time.Time
	havePrev := false

	for _, ev := range events {
		switch ev.Type {
		case session.TypeSessionStart:
			var d session.SessionStart
			if ev.Decode(&d) == nil {
				root.Attributes["session_id"] = d.ID
				root.Attributes["model"] = d.Model
				root.Attributes["workdir"] = d.WorkDir
			}
		case session.TypeTurnStart:
			var d session.TurnStart
			if ev.Decode(&d) == nil {
				turn = &Span{
					Name:       fmt.Sprintf("Turn-%d", d.Turn),
					StartTime:  ev.TS,
					Attributes: map[string]interface{}{"turn": d.Turn},
				}
				root.Children = append(root.Children, turn)
			}
		case session.TypeContextCompacted:
			var d session.ContextCompacted
			if ev.Decode(&d) == nil && turn != nil && d.Model != nil {
				addModels(turn, *d.Model)
			}
		case session.TypeAssistantMessage:
			var d session.AssistantMessage
			if ev.Decode(&d) == nil && turn != nil {
				if len(d.Models) > 0 {
					addModels(turn, d.Models...)
					break
				}
				span := &Span{
					Name:       "LLM." + phaseLabel(d.Phase),
					StartTime:  startOf(ev, prevTS, havePrev),
					EndTime:    ev.TS,
					Attributes: map[string]interface{}{"phase": d.Phase},
				}
				if d.Usage != nil {
					span.Attributes["prompt_tokens"] = d.Usage.PromptTokens
					span.Attributes["completion_tokens"] = d.Usage.CompletionTokens
				}
				span.DurationMs = span.EndTime.Sub(span.StartTime).Milliseconds()
				turn.Children = append(turn.Children, span)
			}
		case session.TypeAssistantError:
			var d session.AssistantError
			if ev.Decode(&d) == nil && turn != nil {
				if len(d.Models) > 0 {
					addModels(turn, d.Models...)
					break
				}
				span := &Span{
					Name:      "LLM." + phaseLabel(d.Phase),
					StartTime: startOf(ev, prevTS, havePrev),
					EndTime:   ev.TS,
					Attributes: map[string]interface{}{
						"phase":      d.Phase,
						"error_kind": string(d.ErrorKind),
					},
				}
				span.DurationMs = span.EndTime.Sub(span.StartTime).Milliseconds()
				turn.Children = append(turn.Children, span)
			}
		case session.TypeToolResult:
			var d session.ToolResult
			if ev.Decode(&d) == nil && turn != nil {
				if d.Observation != nil {
					d.Name = d.Observation.Name
				}
				attrs := map[string]interface{}{
					"tool_name": d.Name,
					"is_error":  d.IsError,
				}
				if d.ErrorKind != "" {
					attrs["error_kind"] = string(d.ErrorKind)
				}
				span := &Span{
					Name:       "Tool." + d.Name,
					StartTime:  ev.TS.Add(-time.Duration(d.DurationMS) * time.Millisecond),
					EndTime:    ev.TS,
					DurationMs: d.DurationMS,
					Attributes: attrs,
				}
				if o := d.Observation; o != nil {
					span.StartTime, span.EndTime, span.DurationMs = o.Started, o.Ended, o.DurationMS
					attrs["call_ref"] = o.Ref
					attrs["status"] = o.Status
				}
				turn.Children = append(turn.Children, span)
			}
		case session.TypeTurnEnd:
			var d session.TurnEnd
			if ev.Decode(&d) == nil && turn != nil {
				turn.EndTime = ev.TS
				turn.DurationMs = ev.TS.Sub(turn.StartTime).Milliseconds()
				turn.Attributes["reason"] = d.Reason
				turn = nil
			}
		}
		prevTS = ev.TS
		havePrev = true
	}
	return root
}

func addModels(turn *Span, models ...session.ModelObservation) {
	for _, m := range models {
		attrs := map[string]any{"phase": m.Phase, "stop": m.Stop, "streaming": m.Stream}
		if m.Error != "" {
			attrs["error_kind"] = string(m.Error)
		}
		if u := m.Tokens; u != nil {
			if u.Input != nil {
				attrs["prompt_tokens"] = *u.Input
			}
			if u.Output != nil {
				attrs["completion_tokens"] = *u.Output
			}
		}
		turn.Children = append(turn.Children, &Span{Name: "LLM." + phaseLabel(m.Phase), StartTime: m.Started, EndTime: m.Ended, DurationMs: m.DurationMS, Attributes: attrs})
	}
}

// startOf 返回 LLM 调用的起点：有前一条事件时取它的 TS，否则退化为本条事件（零时长）。
func startOf(ev session.Event, prevTS time.Time, havePrev bool) time.Time {
	if havePrev {
		return prevTS
	}
	return ev.TS
}

// phaseLabel 把阶段值转成 Span 名后缀，保持与旧 trace 文件一致的命名。
func phaseLabel(phase string) string {
	if phase == "summary" {
		return "Summary"
	}
	if phase == session.PhaseThinking {
		return "Thinking"
	}
	return "Action"
}

// ExportTraceToFile 把派生出的根 Span 序列化成 JSON 文件，便于人类与工具阅读。
func ExportTraceToFile(root *Span, workDir, sessionID string) error {
	traceDir := filepath.Join(workDir, ".claw", "traces")
	if err := os.MkdirAll(traceDir, 0o755); err != nil {
		return err
	}
	// UnixNano 避免同一秒内多次运行导致文件碰撞。
	filename := filepath.Join(traceDir, fmt.Sprintf("trace_%s_%d.json", sessionID, time.Now().UnixNano()))
	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filename, data, 0o644)
}

// EnrichWithMetrics 把四类指标（延迟、成本、工具错误率、轮次）注入根 Span 的 attributes，
// 使导出的 trace JSON 自包含，不需要再反查事件日志。
// 纯函数：只修改传入的 root，不读文件、不调模型。
func EnrichWithMetrics(root *Span, m Metrics) {
	if root == nil {
		return
	}
	attrs := root.Attributes
	if attrs == nil {
		attrs = map[string]interface{}{}
		root.Attributes = attrs
	}
	// 延迟
	attrs["turns"] = m.Turns
	attrs["tool_calls"] = m.ToolCalls
	attrs["tool_duration_ms"] = m.ToolDurationMs
	// 成本
	attrs["prompt_tokens"] = m.PromptTokens
	attrs["completion_tokens"] = m.CompletionTokens
	attrs["cost_cny"] = m.Cost
	// 错误率
	attrs["tool_errors"] = m.ToolErrors
	if m.ToolCalls > 0 {
		attrs["tool_error_rate"] = float64(m.ToolErrors) / float64(m.ToolCalls)
	}
	// 会话结束原因（判断是正常结束还是超预算）
	attrs["end_reason"] = m.EndReason
}

// BudgetAlert 检查指标是否超出预算上限，返回非空警告列表。
// 阈值来自 docs/budget.md 单任务建议值；调用方可选择打日志或拦截。
func BudgetAlert(m Metrics) []string {
	const (
		maxTurns  = 25
		maxTokens = 50_000
	)
	var warnings []string
	if m.Turns >= maxTurns {
		warnings = append(warnings, fmt.Sprintf("轮次 %d 已达上限 %d", m.Turns, maxTurns))
	}
	total := m.PromptTokens + m.CompletionTokens
	if total >= maxTokens {
		warnings = append(warnings, fmt.Sprintf("Token 消耗 %d 达到单任务上限 %d", total, maxTokens))
	}
	return warnings
}
