package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"net"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/engine"
	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

// chatBusiness registers ONLY a confined read tool. It does not automatically
// load host/project prompts through a filesystem path outside that boundary.
func chatBusiness() business.Business {
	return business.Business{
		Name: "web",
		Tools: func(workDir string) []tools.BaseTool {
			return []tools.BaseTool{newWorkspaceReadTool(workDir)}
		},
		Policy: func(_ context.Context, call policy.Call) policy.Verdict {
			deny := policy.Verdict{Decision: policy.Deny, Reason: "Web 仅允许读取当前私有工作区的非平台文件"}
			if !call.Known || call.SideEffect || call.Tool != "read_file" {
				return deny
			}
			var args struct {
				Path string `json:"path"`
			}
			if json.Unmarshal(call.Arguments, &args) != nil {
				return deny
			}
			if _, err := workspace.RelativeReadPath(args.Path); err != nil {
				return deny
			}
			return policy.Verdict{Decision: policy.Allow}
		},
		EnableSubagent: false,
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
	addr := flag.String("addr", "127.0.0.1:8787", "Web 监听地址；本地身份模式仅允许显式回环 IP")
	configFile := flag.String("platform-config", "", "管理员平台目录、不可变语料与本地虚构身份配置文件")
	localDev := flag.Bool("local-dev-auth", false, "显式启用仅限回环的虚构身份登录；不是生产认证")
	// Retain model/budget flags for the later executor, but NEVER start legacy
	// chat while durable scheduling and safe event projection are unavailable.
	flag.String("base-url", "", "服务器模型端点；步骤 5 接入执行器后生效")
	flag.String("model", "", "服务器模型；步骤 5 接入执行器后生效")
	flag.Bool("thinking", false, "预留服务器思考配置；不向浏览器公开思考正文")
	flag.String("dir", "", "已停用：共享宿主工作区不能用于多用户 Web")
	flag.String("session", "", "已停用：会话 ID 必须由平台生成")
	defaults := defaultRunLimits()
	turns := flag.Int("max-turns", defaults.turns, "服务器每次运行轮数上限，必须为正")
	tokens := flag.Int("max-tokens", defaults.tokens, "服务器每次运行额度，必须为正")
	duration := flag.Duration("max-duration", defaults.duration, "服务器每次运行时长上限，必须为正")
	flag.Parse()
	if *turns <= 0 || *tokens <= 0 || *duration <= 0 {
		log.Fatal("Web 运行预算必须为正数")
	}
	deprecated := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "dir" || f.Name == "session" {
			deprecated = true
		}
	})
	if deprecated {
		log.Fatal("旧共享 -dir/-session 入口已关闭；请使用平台私有工作区配置")
	}
	// Fail closed until a deployment's trusted login adapter is wired. There is
	// no fallback identity, no default administrator and no trusted client header.
	if !*localDev {
		log.Fatal("生产认证适配器尚未配置；拒绝启动。仅本地测试可显式使用 -local-dev-auth")
	}
	if err := auth.ValidateLocalAddress(*addr); err != nil {
		log.Fatal(err)
	}
	cfg, err := loadPlatformConfig(*configFile)
	if err != nil {
		log.Fatal("平台配置无效，请检查受控配置与分离目录")
	}
	catalog, err := workspace.NewCatalog(cfg.Corpora)
	if err != nil {
		log.Fatal("语料清单无效")
	}
	manager, err := workspace.NewManager(cfg.Roots, catalog, workspace.DefaultLimits())
	if err != nil {
		log.Fatal("私有工作区管理器初始化失败，请检查目录权限与创建记录")
	}
	defer manager.Close()
	login, err := localLoginAdapter(cfg.Roots.State, cfg.LocalPrincipals)
	if err != nil {
		log.Fatal("本地登录凭证文件初始化失败；不会覆盖已有文件或输出凭证")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	listener, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal("Web 监听失败")
	}
	defer listener.Close()
	origin := "http://" + listener.Addr().String()
	browserAuth, err := auth.New(origin, false, 128, time.Hour)
	if err != nil {
		log.Fatal("本地认证配置无效")
	}
	platform := &webPlatform{auth: browserAuth, local: browserAuth, localLogin: login, workspaces: manager, catalog: catalog}
	server := newHTTPServer(*addr, platform) // never mount shared-chat handlers
	log.Printf("[Web] 本地身份边界启动：%s；旧共享路由已关闭，持久 API 尚未就绪", origin)
	log.Printf("[Web] 虚构身份登录凭证仅保存在平台 state/local-login.json；不要写入聊天、仓库或 Agent 工作区")
	if err := runWebServer(ctx, server, listener, platform); err != nil {
		log.Printf("[Web] 服务退出未完成正常收尾")
		os.Exit(1)
	}
}
