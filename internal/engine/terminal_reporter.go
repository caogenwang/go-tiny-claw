package engine

import (
	"context"
	"fmt"
	"strings"
)

type TerminalReporter struct {
	streaming bool // true 表示本轮已进入流式模式，OnMessage 跳过重播
}

func NewTerminalReporter() *TerminalReporter {
	return &TerminalReporter{}
}

func (r *TerminalReporter) OnThinking(ctx context.Context) {
	fmt.Printf("\n[🤔 思考中] 模型正在推理...\n")
}

func (r *TerminalReporter) OnToolCall(ctx context.Context, toolName string, args string) {
	fmt.Printf("[🛠️ 调用工具] %s\n", toolName)
	displayArgs := strings.ReplaceAll(args, "\n", "\\n")
	displayArgs = strings.ReplaceAll(displayArgs, "\r", "\\r")
	if len(displayArgs) > 150 {
		displayArgs = displayArgs[:150] + "... (已截断)"
	}
	fmt.Printf("   参数: %s\n", displayArgs)
}

func (r *TerminalReporter) OnToolResult(ctx context.Context, toolName string, result string, isError bool) {
	if isError {
		fmt.Printf("[❌ 执行失败] %s\n", toolName)
		if result != "" {
			fmt.Printf("   错误: %s\n", result)
		}
	} else {
		fmt.Printf("[✅ 执行成功] %s\n", toolName)
	}
	r.streaming = false // 下一轮重置
}

// OnChunk 实现 ChunkReporter：流式 delta 逐字符输出，首个 chunk 打印前缀。
func (r *TerminalReporter) OnChunk(ctx context.Context, text string) {
	if !r.streaming {
		fmt.Printf("\n🤖 Agent 回复:\n")
		r.streaming = true
	}
	fmt.Print(text)
}

func (r *TerminalReporter) OnMessage(ctx context.Context, content string) {
	if content == "" {
		return
	}
	// 流式模式下 chunk 已全部输出，只补一个换行。
	if r.streaming {
		fmt.Printf("\n\n")
		r.streaming = false
		return
	}
	fmt.Printf("\n🤖 Agent 回复:\n%s\n\n", content)
}
