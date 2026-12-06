package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	ctxpkg "github.com/caogenwang/go-tiny-claw/internal/context"
	"github.com/caogenwang/go-tiny-claw/internal/engine"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/provider"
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
	mu     sync.Mutex
	subs   map[chan string]bool
	closed bool
}

func newSSEReporter() *sseReporter { return &sseReporter{subs: map[chan string]bool{}} }

func (r *sseReporter) sub() chan string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || len(r.subs) >= maxLegacyStreams {
		return nil
	}
	ch := make(chan string, 32)
	r.subs[ch] = true
	return ch
}

func (r *sseReporter) unsub(ch chan string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.subs[ch] {
		delete(r.subs, ch)
		close(ch)
	}
}

func (r *sseReporter) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	for ch := range r.subs {
		delete(r.subs, ch)
		close(ch)
	}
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
		default: // 慢订阅者断开，不静默丢消息，也不阻塞运行。
			delete(r.subs, ch)
			close(ch)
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

func main() {
	workDirPtr := flag.String("dir", ".", "Agent 运行的工作区目录")
	sessionPtr := flag.String("session", "web_default", "会话 ID，刷新后按它重放历史")
	baseURLPtr := flag.String("base-url", "", "OpenAI 兼容端点；留空读 CLAW_BASE_URL，再缺省为智谱")
	modelPtr := flag.String("model", "", "模型名；留空读 CLAW_MODEL，再缺省为 glm-4.5-air")
	addrPtr := flag.String("addr", "127.0.0.1:8787", "旧 Web 仅用于本地回归；容器内可显式监听 0.0.0.0，宿主机端口仍须仅发布到回环")
	thinkingPtr := flag.Bool("thinking", false, "每轮先请求一次思考阶段并在页面显示思考过程（每轮多一次模型调用）")
	defaults := defaultRunLimits()
	turnsPtr := flag.Int("max-turns", defaults.turns, "服务器每次运行的有限轮数上限，必须为正")
	tokensPtr := flag.Int("max-tokens", defaults.tokens, "服务器每次运行的已记录 token 额度，非硬性账单上限，必须为正")
	durationPtr := flag.Duration("max-duration", defaults.duration, "服务器每次运行时长上限，必须为正")
	flag.Parse()
	if *turnsPtr <= 0 || *tokensPtr <= 0 || *durationPtr <= 0 {
		log.Fatal("Web 运行预算必须为正数，不能禁用限制")
	}
	if *sessionPtr == "" || strings.ContainsAny(*sessionPtr, "/\\\\") || *sessionPtr == "." || *sessionPtr == ".." {
		log.Fatal("会话 ID 无效")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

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
		parent:    ctx,
		limits:    runLimits{turns: *turnsPtr, tokens: *tokensPtr, duration: *durationPtr},
	}

	listener, err := net.Listen("tcp", *addrPtr)
	if err != nil {
		log.Fatalf("监听失败: %v", err)
	}
	displayAddr := strings.Replace(listener.Addr().String(), "0.0.0.0", "127.0.0.1", 1)
	log.Printf("🌐 go-tiny-claw Web 启动: http://%s  (监听 %s, 工作区: %s, 模型: %s, 会话: %s, 显示思考: %v)",
		displayAddr, listener.Addr(), workDir, ep.Model, *sessionPtr, *thinkingPtr)
	log.Printf("[Web] 旧共享入口仅用于本地回归，尚无多用户鉴权；预算 turns=%d tokens=%d duration=%s", *turnsPtr, *tokensPtr, *durationPtr)
	if err := runWebServer(ctx, newWebServer(*addrPtr, c), listener, c); err != nil {
		log.Printf("[Web] 服务退出未完成正常收尾: %v", err)
		os.Exit(1)
	}
}
