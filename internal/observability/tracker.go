package observability

import (
	"context"
	"log"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/provider"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

var PricingModel = map[string]struct {
	InputPrice  float64
	OutputPrice float64
}{
	"glm-4.5-air": {InputPrice: 0.15, OutputPrice: 0.15},
}

// CostCNY 按价格表把 token 换算成金额。
// 价格会变，所以金额是派生指标，不写进事件（见 docs/00-design-constraints.md §2.2）。
func CostCNY(modelName string, promptTokens, completionTokens int) float64 {
	price, ok := PricingModel[modelName]
	if !ok {
		return 0
	}
	return (float64(promptTokens)*price.InputPrice + float64(completionTokens)*price.OutputPrice) / 1000000.0
}

// CostTracker 记录每次模型调用的延迟与用量。
// 它只打日志，不累计：累计量从事件日志派生，避免出现内存与日志两份账。
type CostTracker struct {
	nextProvider provider.LLMProvider
	modelName    string
}

func NewCostTracker(next provider.LLMProvider, modelName string) *CostTracker {
	return &CostTracker{
		nextProvider: next,
		modelName:    modelName,
	}
}

func (t *CostTracker) Generate(ctx context.Context, msgs []schema.Message, availableTools []schema.ToolDefinition) (*schema.Message, error) {
	startTime := time.Now()

	respMsg, err := t.nextProvider.Generate(ctx, msgs, availableTools)

	latency := time.Since(startTime)

	if err != nil {
		log.Printf("[Tracker] ❌ API 调用失败，耗时: %v\n", latency)
		return respMsg, err
	}

	if respMsg.Usage != nil {
		promptTokens := respMsg.Usage.PromptTokens
		completionTokens := respMsg.Usage.CompletionTokens
		cost := CostCNY(t.modelName, promptTokens, completionTokens)

		log.Printf("[Tracker] 📊 API 调用完成 | 耗时: %v | 输入: %d tk | 输出: %d tk | 花费: ¥%.6f\n",
			latency, promptTokens, completionTokens, cost)
	} else {
		log.Printf("[Tracker] ⚠️ API 调用完成，但未返回 Usage 数据 | 耗时: %v\n", latency)
	}

	return respMsg, nil
}
