package observability

import (
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// PricingModel 是模型单价表（元 / 百万 token）。
// 价格会变，所以金额是派生指标：按现价从 token 算，不写进事件（见 docs/00-design-constraints.md §2.2）。
var PricingModel = map[string]struct {
	InputPrice  float64
	OutputPrice float64
}{
	"glm-4.5-air": {InputPrice: 0.15, OutputPrice: 0.15},
}

// CostCNY 按价格表把 token 换算成金额；未知模型返回 0。
func CostCNY(modelName string, promptTokens, completionTokens int) float64 {
	price, ok := PricingModel[modelName]
	if !ok {
		return 0
	}
	return (float64(promptTokens)*price.InputPrice + float64(completionTokens)*price.OutputPrice) / 1000000.0
}

// Metrics 是从事件日志派生的一组指标。它是纯函数：只读事件，不读时钟、不写文件（I8）。
type Metrics struct {
	ModelCalls       int     // 模型调用次数（assistant/message + assistant/error）
	PromptTokens     int     // 累计输入 token
	CompletionTokens int     // 累计输出 token
	ToolCalls        int     // 工具执行次数
	ToolErrors       int     // 工具失败次数
	ToolDurationMs   int64   // 工具累计耗时
	Turns            int     // 完成的轮数（turn/end 数）
	EndReason        string  // 会话结束原因（session/end）
	DurationMs       int64   // 会话墙钟时长（首末事件 TS 之差）
	Cost             float64 // 按价格表算出的金额
}

// DeriveMetrics 从事件日志派生指标。model 只用于按价格表算金额。
func DeriveMetrics(events []session.Event, model string) Metrics {
	var m Metrics
	for _, ev := range events {
		switch ev.Type {
		case session.TypeAssistantMessage:
			m.ModelCalls++
			var d session.AssistantMessage
			if ev.Decode(&d) == nil && d.Usage != nil {
				m.PromptTokens += d.Usage.PromptTokens
				m.CompletionTokens += d.Usage.CompletionTokens
			}
		case session.TypeAssistantError:
			m.ModelCalls++
		case session.TypeToolResult:
			m.ToolCalls++
			var d session.ToolResult
			if ev.Decode(&d) == nil {
				if d.IsError {
					m.ToolErrors++
				}
				m.ToolDurationMs += d.DurationMS
			}
		case session.TypeTurnEnd:
			m.Turns++
		case session.TypeSessionEnd:
			var d session.SessionEnd
			if ev.Decode(&d) == nil {
				m.EndReason = d.Reason
			}
		}
	}
	if len(events) > 0 {
		m.DurationMs = events[len(events)-1].TS.Sub(events[0].TS).Milliseconds()
	}
	m.Cost = CostCNY(model, m.PromptTokens, m.CompletionTokens)
	return m
}
