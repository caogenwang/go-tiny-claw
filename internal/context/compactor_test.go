package context

import (
	"strings"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

func TestCompactBelowThresholdIsNoop(t *testing.T) {
	c := NewCompactor(1000, 2)
	msgs := []schema.Message{
		{Role: schema.RoleSystem, Content: "sys"},
		{Role: schema.RoleAssistant, Content: "hi"},
	}

	got := c.Compact(msgs)
	if len(got) != len(msgs) {
		t.Fatalf("未超阈值不应压缩，实际长度 %d", len(got))
	}
	if got[0].Content != "sys" || got[1].Content != "hi" {
		t.Fatal("未超阈值时内容不应被改写")
	}
}

// 压缩不能动系统提示，也不能动最近 N 条：
// 前者是每一轮都必须原样存在的纪律，后者是模型当前的判断依据。
func TestCompactKeepsSystemAndRecent(t *testing.T) {
	c := NewCompactor(50, 2)

	longThinking := strings.Repeat("思考过程", 60) // 720 字节，超过折叠阈值
	longOutput := strings.Repeat("工具输出", 100)  // 900 字节，超过清理阈值
	recentThinking := "最近的思考"
	recentOutput := "最近的输出"

	msgs := []schema.Message{
		{Role: schema.RoleSystem, Content: "系统提示，必须原样保留"},
		{Role: schema.RoleAssistant, Content: longThinking},
		{Role: schema.RoleUser, ToolCallID: "1", Content: longOutput},
		{Role: schema.RoleAssistant, Content: recentThinking},
		{Role: schema.RoleUser, ToolCallID: "2", Content: recentOutput},
	}

	got := c.Compact(msgs)

	if len(got) != len(msgs) {
		t.Fatalf("压缩不应增删消息，实际 %d 条", len(got))
	}
	if got[0].Content != msgs[0].Content {
		t.Fatalf("系统提示被改写: %q", got[0].Content)
	}
	if !strings.Contains(got[1].Content, "早期的推理思考过程已折叠") {
		t.Fatalf("早期推理未被折叠: %q", got[1].Content)
	}
	if !strings.Contains(got[2].Content, "已被系统强制清理") {
		t.Fatalf("早期工具输出未被清理: %q", got[2].Content)
	}
	if got[3].Content != recentThinking || got[4].Content != recentOutput {
		t.Fatalf("最近的消息被改动: %q / %q", got[3].Content, got[4].Content)
	}
}
