// Package provider 包含 LLMProvider 的实现以及测试用的 MockProvider。
package provider

import (
	"context"
	"fmt"

	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

// MockResponse 描述 MockProvider 在某轮的返回行为。
type MockResponse struct {
	// Message 直接返回此消息（非空时优先）。
	Message *schema.Message
	// Err 若非 nil，Generate 返回此错误。
	Err error
}

// MockProvider 是一个可脚本化的 LLMProvider，适合单元测试和 eval：
// 按 Responses 切片顺序逐轮返回，超出后若设置了 Default 则一直用它，
// 否则返回错误。
type MockProvider struct {
	// Responses 按轮次顺序消费，每次 Generate 取第一个弹出。
	Responses []MockResponse
	// Default 是消耗完 Responses 后的默认响应（nil 表示报错）。
	Default *MockResponse
	// Calls 记录每次 Generate 收到的消息（方便断言）。
	Calls [][]schema.Message

	idx int
}

// Generate 实现 LLMProvider 接口。
func (m *MockProvider) Generate(_ context.Context, msgs []schema.Message, _ []schema.ToolDefinition) (*schema.Message, error) {
	m.Calls = append(m.Calls, append([]schema.Message(nil), msgs...))
	if m.idx < len(m.Responses) {
		r := m.Responses[m.idx]
		m.idx++
		if r.Err != nil {
			return nil, r.Err
		}
		return r.Message, nil
	}
	if m.Default != nil {
		if m.Default.Err != nil {
			return nil, m.Default.Err
		}
		return m.Default.Message, nil
	}
	return nil, fmt.Errorf("MockProvider: no response configured for call %d", m.idx+1)
}

// TextResponse 是构造纯文本 MockResponse 的便利函数。
func TextResponse(text string) MockResponse {
	return MockResponse{Message: &schema.Message{Role: schema.RoleAssistant, Content: text}}
}

// ErrResponse 是构造错误 MockResponse 的便利函数。
func ErrResponse(err error) MockResponse {
	return MockResponse{Err: err}
}
