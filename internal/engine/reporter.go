package engine

import "context"

type Reporter interface {
	OnThinking(ctx context.Context)
	OnToolCall(ctx context.Context, toolName string, args string)
	OnToolResult(ctx context.Context, toolName string, result string, isError bool)
	OnMessage(ctx context.Context, content string)
}

// ThoughtReporter 是 Reporter 的可选扩展：实现了它的输出通道能拿到思考阶段的正文。
// OnThinking 只表示「开始思考」；正文在对应的 assistant/message(phase=thinking)
// 落盘之后才经 OnThought 上报，因此不存在「展示过但没记录」的思考内容。
// 做成可选接口而不是给 Reporter 加方法：不关心思考正文的通道不需要跟着改。
type ThoughtReporter interface {
	OnThought(ctx context.Context, content string)
}

// ChunkReporter 是 Reporter 的可选扩展：实现了它的输出通道能逐 chunk 渲染流式文本。
// 当 provider 支持 StreamingProvider 且 reporter 实现了 ChunkReporter 时，
// 引擎走流式路径，每个文本 delta 触发一次 OnChunk；流结束后 OnMessage 不再重复调用。
// 不关心流式渲染的通道（如测试用 reporter）无需实现此接口，引擎自动降级为非流式。
type ChunkReporter interface {
	OnChunk(ctx context.Context, text string)
}
