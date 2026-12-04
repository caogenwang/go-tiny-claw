package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	ctxpkg "github.com/caogenwang/go-tiny-claw/internal/context"
	"github.com/caogenwang/go-tiny-claw/internal/engine"
	"github.com/caogenwang/go-tiny-claw/internal/harness"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/provider"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

// chatBusiness 是网页聊天业务：只读模式，bash/write 全部拒绝。
func chatBusiness() business.Business {
	return business.Business{
		Name: "web",
		Tools: func(workDir string) []tools.BaseTool {
			return []tools.BaseTool{
				tools.NewReadFileTool(workDir),
				tools.NewWriteFileTool(workDir),
				tools.NewBashTool(workDir),
				tools.NewEditFileTool(workDir),
			}
		},
		Prompt: business.PromptLayers{
			Dynamic: func(state business.State) string {
				return ctxpkg.LoadProjectContext(state.WorkDir)
			},
		},
		// Web 环境：read 放行，bash/write/edit 拒绝（规则链已包含策略判定）
		Policy: func(ctx context.Context, call policy.Call) policy.Verdict {
			rules := policy.WebServerRules()
			approver := policy.NewPolicyApprover(rules)
			allowed, reason := approver(ctx, call, "")
			if allowed {
				return policy.Verdict{Decision: policy.Allow}
			}
			return policy.Verdict{Decision: policy.Deny, Reason: reason}
		},
		EnableSubagent: false, // Web 只读环境，subagent 意义不大
	}
}

// sseReporter 把运行过程广播给所有 SSE 订阅者。它实现 engine.Reporter。
type sseReporter struct {
	mu   sync.Mutex
	subs map[chan string]bool
}

func newSSEReporter() *sseReporter { return &sseReporter{subs: map[chan string]bool{}} }

func (r *sseReporter) sub() chan string {
	ch := make(chan string, 32)
	r.mu.Lock()
	r.subs[ch] = true
	r.mu.Unlock()
	return ch
}

func (r *sseReporter) unsub(ch chan string) {
	r.mu.Lock()
	delete(r.subs, ch)
	r.mu.Unlock()
}

func (r *sseReporter) broadcast(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for ch := range r.subs {
		select {
		case ch <- string(data):
		default: // 慢订阅者丢弃，不阻塞运行
		}
	}
}

func (r *sseReporter) OnThinking(context.Context) {
	r.broadcast(map[string]any{"type": "thinking"})
}

// OnThought 实现可选的 engine.ThoughtReporter：思考阶段的正文落盘后推给前端。
func (r *sseReporter) OnThought(_ context.Context, content string) {
	r.broadcast(map[string]any{"type": "thought", "content": content})
}

func (r *sseReporter) OnMessage(_ context.Context, content string) {
	r.broadcast(map[string]any{"type": "message", "content": content})
}
func (r *sseReporter) OnToolCall(_ context.Context, name, args string) {
	r.broadcast(map[string]any{"type": "tool_call", "name": name, "args": args})
}
func (r *sseReporter) OnToolResult(_ context.Context, name, result string, isError bool) {
	r.broadcast(map[string]any{"type": "tool_result", "name": name, "result": result, "is_error": isError})
}

// 编译期确认两个接口都满足：ThoughtReporter 靠类型断言接入，
// 签名一旦写错不会报错，只会让思考正文静默地不再上报。
var (
	_ engine.Reporter        = (*sseReporter)(nil)
	_ engine.ThoughtReporter = (*sseReporter)(nil)
)

// PLACEHOLDER_CHAT

// chat 持有一个会话的运行状态：inbox 收集中途消息，running/cancel 管理当前这次 Run。
type chat struct {
	workDir   string
	sessionID string
	model     string
	thinking  bool // 为真时每轮先跑一次思考阶段，正文经 SSE 推给前端
	provider  provider.LLMProvider
	biz       business.Business
	inbox     *engine.Inbox
	rep       *sseReporter

	mu      sync.Mutex
	running bool
	cancel  context.CancelFunc
}

// start 在空闲时启动一次 Run；运行中收到消息则进 inbox，由当前 Run 在轮边界排空。
func (c *chat) start(prompt string) {
	c.mu.Lock()
	if c.running {
		if prompt != "" {
			c.inbox.Push(prompt)
		}
		c.mu.Unlock()
		return
	}
	c.running = true
	ctx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel
	c.mu.Unlock()

	go func() {
		err := c.doRun(ctx, prompt)
		c.mu.Lock()
		c.running = false
		c.cancel = nil
		c.mu.Unlock()
		c.rep.broadcast(map[string]any{"type": "done", "error": errString(err)})
		// 末轮之后到达的消息还留在 inbox：用空 prompt 再跑一次把它排空。
		if c.inbox.HasPending() {
			c.start("")
		}
	}()
}

func (c *chat) doRun(ctx context.Context, prompt string) error {
	_, err := harness.Run(ctx, c.biz, harness.Options{
		WorkDir:   c.workDir,
		Model:     c.model,
		Provider:  c.provider,
		SessionID: c.sessionID,
		Prompt:    prompt,
		Thinking:  c.thinking,
		Reporter:  c.rep,
		Inbox:     c.inbox,
		MaxTurns:  engine.DefaultMaxTurns,
	})
	return err
}

func (c *chat) cancelRun() {
	c.mu.Lock()
	cancel := c.cancel
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// PLACEHOLDER_HANDLERS

func (c *chat) handleMessage(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Text == "" {
		http.Error(w, "缺少 text", http.StatusBadRequest)
		return
	}
	c.start(body.Text)
	w.WriteHeader(http.StatusOK)
}

func (c *chat) handleCancel(w http.ResponseWriter, _ *http.Request) {
	c.cancelRun()
	w.WriteHeader(http.StatusOK)
}

func (c *chat) handleStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "不支持流式", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	ch := c.rep.sub()
	defer c.rep.unsub(ch)
	for {
		select {
		case msg := <-ch:
			fmt.Fprintf(w, "data: %s\n\n", msg)
			flusher.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

func (c *chat) handleSession(w http.ResponseWriter, _ *http.Request) {
	path := filepath.Join(c.workDir, ".claw", "sessions", c.sessionID+".jsonl")
	events, err := session.Read(path)
	if err != nil {
		// 会话尚不存在时返回空列表，前端按新会话渲染。
		events = []session.Event{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(events)
}

func main() {
	workDirPtr := flag.String("dir", ".", "Agent 运行的工作区目录")
	sessionPtr := flag.String("session", "web_default", "会话 ID，刷新后按它重放历史")
	baseURLPtr := flag.String("base-url", "", "OpenAI 兼容端点；留空读 CLAW_BASE_URL，再缺省为智谱")
	modelPtr := flag.String("model", "", "模型名；留空读 CLAW_MODEL，再缺省为 glm-4.5-air")
	addrPtr := flag.String("addr", "0.0.0.0:8787", "监听地址；本机访问用 127.0.0.1:8787，局域网访问用 0.0.0.0:8787")
	thinkingPtr := flag.Bool("thinking", false, "每轮先请求一次思考阶段并在页面显示思考过程（每轮多一次模型调用）")
	flag.Parse()

	workDir, err := filepath.Abs(*workDirPtr)
	if err != nil {
		log.Fatalf("解析工作区失败: %v", err)
	}
	ep, err := provider.ResolveEndpoint(*baseURLPtr, *modelPtr, "")
	if err != nil {
		log.Fatalf("解析模型端点失败: %v", err)
	}

	c := &chat{
		workDir:   workDir,
		sessionID: *sessionPtr,
		model:     ep.Model,
		thinking:  *thinkingPtr,
		provider:  provider.NewOpenAICompatibleProvider(ep.BaseURL, ep.APIKey, ep.Model),
		biz:       chatBusiness(),
		inbox:     new(engine.Inbox),
		rep:       newSSEReporter(),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, chatPage)
	})
	mux.HandleFunc("/api/message", c.handleMessage)
	mux.HandleFunc("/api/cancel", c.handleCancel)
	mux.HandleFunc("/api/stream", c.handleStream)
	mux.HandleFunc("/api/session", c.handleSession)

	displayAddr := strings.Replace(*addrPtr, "0.0.0.0", "127.0.0.1", 1)
	log.Printf("🌐 go-tiny-claw Web 启动: http://%s  (监听 %s, 工作区: %s, 模型: %s, 会话: %s, 显示思考: %v)",
		displayAddr, *addrPtr, workDir, ep.Model, *sessionPtr, *thinkingPtr)
	srv := &http.Server{
		Addr:              *addrPtr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	if err := srv.ListenAndServe(); err != nil {
		log.Fatalf("服务退出: %v", err)
	}
}
