package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/engine"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

// fakeThought 是 fakeProvider 在思考阶段返回的正文。
const fakeThought = "用户在打招呼，直接回应即可"

// fakeProvider 第一轮回一条纯文本结束任务，让 Web 装配测试不依赖网络与真实模型。
// 思考阶段的调用不带工具清单，据此回一段可辨认的思考正文。
type fakeProvider struct{ n int }

func (p *fakeProvider) Generate(_ context.Context, _ []schema.Message, defs []schema.ToolDefinition) (*schema.Message, error) {
	p.n++
	if len(defs) == 0 {
		return &schema.Message{Role: schema.RoleAssistant, Content: fakeThought}, nil
	}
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

// 开启思考后，SSE 依次广播 thinking → thought（带正文）→ message → done；
// 刷新重放用的 /api/session 里，这段思考是一条 phase=thinking 的 assistant/message。
func TestChatBroadcastsThought(t *testing.T) {
	c := newTestChat(t)
	c.thinking = true
	ch := c.rep.sub()
	defer c.rep.unsub(ch)

	c.start("你好")

	var types []string
	deadline := time.After(5 * time.Second)
	for len(types) == 0 || types[len(types)-1] != "done" {
		select {
		case raw := <-ch:
			var m map[string]any
			if err := json.Unmarshal([]byte(raw), &m); err != nil {
				t.Fatalf("解析广播: %v", err)
			}
			typ, _ := m["type"].(string)
			types = append(types, typ)
			if typ == "thought" && m["content"] != fakeThought {
				t.Fatalf("思考正文不符: %v", m["content"])
			}
		case <-deadline:
			t.Fatalf("等待运行结束超时，已收到: %v", types)
		}
	}
	if want := []string{"thinking", "thought", "message", "done"}; !reflect.DeepEqual(types, want) {
		t.Fatalf("广播顺序不符\n期望: %v\n实际: %v", want, types)
	}

	rec := httptest.NewRecorder()
	c.handleSession(rec, httptest.NewRequest("GET", "/api/session", nil))
	var events []struct {
		Type string `json:"type"`
		Data struct {
			Phase   string `json:"phase"`
			Content string `json:"content"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &events); err != nil {
		t.Fatalf("解析 /api/session: %v", err)
	}
	var sawThought bool
	for _, ev := range events {
		if ev.Type == "assistant/message" && ev.Data.Phase == "thinking" && ev.Data.Content == fakeThought {
			sawThought = true
		}
	}
	if !sawThought {
		t.Fatalf("/api/session 里没有 phase=thinking 的思考消息: %s", rec.Body.String())
	}
}

// 未开启思考时不广播 thinking / thought。
func TestChatWithoutThinkingBroadcastsNoThought(t *testing.T) {
	c := newTestChat(t)
	ch := c.rep.sub()
	defer c.rep.unsub(ch)

	c.start("你好")

	deadline := time.After(5 * time.Second)
	for {
		select {
		case raw := <-ch:
			var m map[string]any
			if err := json.Unmarshal([]byte(raw), &m); err != nil {
				t.Fatalf("解析广播: %v", err)
			}
			switch m["type"] {
			case "thinking", "thought":
				t.Fatalf("未开启思考却广播了 %v", m["type"])
			case "done":
				return
			}
		case <-deadline:
			t.Fatal("等待运行结束超时")
		}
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
