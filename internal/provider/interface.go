// internal/provider/interface.go
package provider

import (
	"context"

	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

// LLMProvider defines the unified interface for communicating with large models
type LLMProvider interface {
	// Generate receives the current context history and available tools list, returns the model response
	Generate(ctx context.Context, messages []schema.Message, availableTools []schema.ToolDefinition) (*schema.Message, error)
}

// SDK 的整数零值也可能表示字段缺失，必须同时读取 JSON 字段的存在性。
func tokenCount(n int64, present bool) *int {
	if !present || int64(int(n)) != n {
		return nil
	}
	v := int(n)
	return &v
}

// 部分用量仅用于观测，缺少的字段不能按零值写进完整用量。
func setTokenCounts(msg *schema.Message, input, output *int) {
	if input != nil && output != nil {
		msg.Usage = &schema.Usage{PromptTokens: *input, CompletionTokens: *output}
	} else if input != nil || output != nil {
		msg.Observed = &schema.TokenCounts{Input: input, Output: output}
	}
}

// StreamingProvider is an optional extension of LLMProvider.
// Providers that implement it can stream text chunks to the caller while
// still returning the fully-assembled Message at the end.
// onChunk is called for each non-empty text delta; tool-call deltas are
// accumulated internally and returned in the final Message.
// Providers that don't support streaming need not implement this interface;
// the engine falls back to Generate automatically.
type StreamingProvider interface {
	GenerateStream(
		ctx context.Context,
		messages []schema.Message,
		availableTools []schema.ToolDefinition,
		onChunk func(text string),
	) (*schema.Message, error)
}
