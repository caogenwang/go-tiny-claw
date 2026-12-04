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
