package main

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/engine"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

// fakeProvider 第一轮回一条纯文本结束任务，让 Web 装配测试不依赖网络与真实模型。
type fakeProvider struct{ n int }

func (p *fakeProvider) Generate(_ context.Context, _ []schema.Message, _ []schema.ToolDefinition) (*schema.Message, error) {
	p.n++
	return &schema.Message{Role: schema.RoleAssistant, Content: "你好，我是助手"}, nil
}

func newTestChat(t *testing.T) *chat {
	t.Helper()
	return &chat{
		workDir:   t.TempDir(),
		sessionID: "test-web",
		model:     "fake",
		provider:  &fakeProvider{},
		biz:       chatBusiness(),
		inbox:     new(engine.Inbox),
		rep:       newSSEReporter(),
	}
}

// 一次运行把助手消息与 done 广播给 SSE 订阅者。
func TestChatRunBroadcasts(t *testing.T) {
	c := newTestChat(t)
	ch := c.rep.sub()
	defer c.rep.unsub(ch)

	c.start("你好")

	var sawMessage, sawDone bool
	deadline := time.After(5 * time.Second)
	for !sawDone {
		select {
		case raw := <-ch:
			var m map[string]any
			if err := json.Unmarshal([]byte(raw), &m); err != nil {
				t.Fatalf("解析广播: %v", err)
			}
			switch m["type"] {
			case "message":
				sawMessage = true
			case "done":
				sawDone = true
			}
		case <-deadline:
			t.Fatal("等待运行结束超时")
		}
	}
	if !sawMessage {
		t.Fatal("未广播助手消息")
	}
}

// 运行中到达的消息进 inbox，不启动第二个 Run。
func TestChatRunningPushesToInbox(t *testing.T) {
	c := newTestChat(t)
	c.mu.Lock()
	c.running = true
	c.mu.Unlock()

	c.start("中途消息")

	if !c.inbox.HasPending() {
		t.Fatal("运行中的消息应进 inbox")
	}
	c.mu.Lock()
	running := c.running
	c.mu.Unlock()
	if !running {
		t.Fatal("运行中不应被覆盖为空闲")
	}
}
