package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/engine"
	"github.com/caogenwang/go-tiny-claw/internal/harness"
	"github.com/caogenwang/go-tiny-claw/internal/mcp"
	"github.com/caogenwang/go-tiny-claw/internal/provider"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/skills"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
	builtin "github.com/caogenwang/go-tiny-claw/skills"
)

// version 由 release 构建时通过 -ldflags "-X main.version=..." 注入。
var version = "dev"

func main() {
	// 1. 命令行参数解析
	promptPtr := flag.String("prompt", "", "要交给 Agent 执行的任务描述")
	workDirPtr := flag.String("dir", ".", "Agent 运行的工作区目录路径 (默认为当前目录)")
	sessionPtr := flag.String("session", "cli_default_session", "指定会话 ID，复用日志并开始新任务")
	verify := flag.String("verify", "", "验收最终答复或指定文件：text、json、png（PNG 必须指定文件）")
	verifyFile := flag.String("verify-file", "", "验收此工作区相对路径，不从模型输出推断")
	repairs := flag.Int("verify-repairs", 0, "最终答复验证失败后允许的无工具修复轮数")
	inspect := flag.Bool("inspect-task", false, "只读恢复最近任务的检查点与操作状态，不调用模型或工具")
	baseURLPtr := flag.String("base-url", "", "OpenAI 兼容端点；留空则读 CLAW_BASE_URL，再缺省为智谱。本地 LM Studio 用 http://localhost:1234/v1")
	modelPtr := flag.String("model", "", "模型名；留空则读 CLAW_MODEL，再缺省为 glm-4.5-air")
	planPtr := flag.Bool("plan", true, "开启 Plan Mode（强制外部化 PLAN.md / TODO.md）")
	thinkingPtr := flag.Bool("thinking", false, "请求模型先输出思考过程")
	maxTurnsPtr := flag.Int("max-turns", engine.DefaultMaxTurns, "轮数上限；到点以 max_turns 结束")
	maxTokensPtr := flag.Int("max-tokens", 0, "会话累计 token 上限（输入+输出）；0 表示不限")
	maxSecondsPtr := flag.Int("max-seconds", 0, "本次运行的墙钟上限（秒）；0 表示不限")
	compactTriggerPtr := flag.Int("compact-trigger", 0, "上下文压缩触发阈值（估算 token 数）；0 表示禁用压缩")
	compactRetainPtr := flag.Int("compact-retain", 3, "压缩时保留的最近轮数（早期轮被丢弃或摘要）")
	summaryModelPtr := flag.String("summary-model", "", "压缩摘要专用的廉价模型；留空则用主模型")
	summaryBaseURLPtr := flag.String("summary-base-url", "", "摘要模型端点；留空则用主端点")
	mcpServerPtr := flag.String("mcp-server", "", "MCP server 命令（stdio transport，含参数整体传入，如 'npx -y @modelcontextprotocol/server-filesystem /tmp'）；可重复指定，逗号分隔多个")
	mcpTimeoutPtr := flag.Int("mcp-timeout", 30, "MCP 工具单次调用超时（秒）")
	versionPtr := flag.Bool("version", false, "打印版本号并退出")
	flag.Parse()

	if *versionPtr {
		fmt.Printf("claw %s\n", version)
		return
	}

	if *promptPtr == "" && !*inspect {
		fmt.Println("用法: go-tiny-claw -prompt \"你的任务描述\" [-dir /path/to/workdir] [-session session_id]")
		fmt.Println("      [-base-url http://localhost:1234/v1 -model qwen2.5-coder-7b-instruct-mlx]")
		os.Exit(1)
	}

	workDir, err := filepath.Abs(*workDirPtr)
	if err != nil {
		log.Fatalf("解析工作区路径失败: %v", err)
	}

	var plan *harness.VerificationPlan
	if *verify != "" || *verifyFile != "" || *repairs != 0 {
		if *inspect || (*verify != "text" && *verify != "json" && *verify != "png") || *verify == "png" && *verifyFile == "" || *repairs < 0 || *verifyFile != "" && *repairs != 0 {
			log.Fatal("产物验证参数不合法")
		}
		plan = &harness.VerificationPlan{Kind: *verify, File: *verifyFile, MaxRepairs: *repairs}
	}
	if *inspect {
		if *promptPtr != "" || *mcpServerPtr != "" {
			log.Fatal("只读检查不能同时指定 -prompt 或 -mcp-server")
		}
		catalog, _, err := skills.Build(skills.Embedded(builtin.Files()), skills.Workspace(workDir))
		if err != nil {
			log.Fatal(err)
		}
		b := clawBusiness(*planPtr, nil)
		available := map[string]bool{"load_skill": true, "spawn_subagent": b.EnableSubagent}
		for _, tool := range b.Tools(workDir) {
			available[tool.Name()] = true
		}
		state, err := harness.InspectLocalTask(workDir, *sessionPtr, catalog, func(name string) bool { return available[name] })
		if err != nil {
			log.Fatal(err)
		}
		if err := json.NewEncoder(os.Stdout).Encode(state); err != nil {
			log.Fatal(err)
		}
		return
	}

	fmt.Println("==================================================")
	fmt.Printf("🚀 启动 go-tiny-claw CLI 引擎...\n")
	fmt.Printf("📁 锁定工作区: %s\n", workDir)
	fmt.Println("==================================================")

	ep, err := provider.ResolveEndpoint(*baseURLPtr, *modelPtr, "")
	if err != nil {
		log.Fatalf("解析模型端点失败: %v", err)
	}
	realProvider := provider.NewOpenAICompatibleProvider(ep.BaseURL, ep.APIKey, ep.Model)

	// 压缩摘要可走专用廉价模型：任一项指定即构造独立 provider。
	var summaryProvider provider.LLMProvider
	if *summaryModelPtr != "" || *summaryBaseURLPtr != "" {
		sep, err := provider.ResolveEndpoint(*summaryBaseURLPtr, *summaryModelPtr, "")
		if err != nil {
			log.Fatalf("解析摘要模型端点失败: %v", err)
		}
		summaryProvider = provider.NewOpenAICompatibleProvider(sep.BaseURL, sep.APIKey, sep.Model)
	}

	var compact session.CompactPolicy
	if *compactTriggerPtr > 0 {
		compact = session.CompactPolicy{TriggerTokens: *compactTriggerPtr, RetainTurns: *compactRetainPtr}
	}

	// MCP server 启动：每个命令是一个独立子进程（stdio transport）。
	// 所有工具汇总后追加到业务工具集。
	var extraTools []tools.BaseTool
	if *mcpServerPtr != "" {
		mcpCtx := context.Background()
		mcpTimeout := time.Duration(*mcpTimeoutPtr) * time.Second
		for _, cmdStr := range splitCommands(*mcpServerPtr) {
			parts := splitArgs(cmdStr)
			if len(parts) == 0 {
				continue
			}
			fmt.Printf("🔌 连接 MCP server: %s\n", parts[0])
			client, err := mcp.Start(mcpCtx, parts[0], parts[1:]...)
			if err != nil {
				log.Fatalf("MCP server 启动失败 (%s): %v", parts[0], err)
			}
			n, err := mcp.RegisterAll(mcpCtx, client, (*mcpToolList)(&extraTools), mcpTimeout)
			if err != nil {
				log.Fatalf("MCP 工具注册失败 (%s): %v", parts[0], err)
			}
			fmt.Printf("   ✅ 注册 %d 个 MCP 工具\n", n)
		}
	}

	// trace 与指标由 harness 从事件日志派生，这里只记一个起点用于收尾文案。
	start := time.Now()

	fmt.Printf("\n🎯 收到任务: %s\n\n", *promptPtr)

	// 2. 装配并启动：业务、模型、预算都从参数来，内核只负责组装
	catalog, issues, err := skills.Build(skills.Embedded(builtin.Files()), skills.Workspace(workDir))
	if err != nil {
		log.Fatalf("加载技能目录失败: %v", err)
	}
	for _, issue := range issues {
		log.Printf("跳过无效技能: %v", issue)
	}
	res, runErr := harness.Run(context.Background(), clawBusiness(*planPtr, extraTools), harness.Options{
		Verification:    plan,
		Skills:          catalog,
		EnableSkillTool: true,

		WorkDir:         workDir,
		Model:           ep.Model,
		Provider:        realProvider,
		SessionID:       *sessionPtr,
		Prompt:          *promptPtr,
		Thinking:        *thinkingPtr,
		Reporter:        engine.NewTerminalReporter(),
		MaxTurns:        *maxTurnsPtr,
		MaxTokens:       *maxTokensPtr,
		MaxDuration:     time.Duration(*maxSecondsPtr) * time.Second,
		Compact:         compact,
		SummaryProvider: summaryProvider,
		// 审批通道：策略返回 Ask 时从终端问一次（业务策略默认全开，不会触发；接入受限策略即生效）。
		Approver: stdinApprover(os.Stdin, os.Stdout),
		OnSession: func(sess *session.Session, resumed bool) {
			if resumed {
				fmt.Printf("♻️  续跑已有会话: %s\n", sess.Path())
			} else {
				fmt.Printf("🆕 新建会话: %s\n", sess.Path())
			}
		},
	})
	if res != nil {
		defer res.Session.Close()
	}

	// 结束原因决定收尾文案：预算或轮数耗尽不是崩溃，但也不是「圆满结束」。
	fmt.Println("\n==================================================")
	switch {
	case runErr == nil:
		fmt.Printf("✨ 任务结束。总耗时: %v\n", time.Since(start))
	case errors.Is(runErr, engine.ErrBudgetExceeded), errors.Is(runErr, engine.ErrMaxTurnsExceeded):
		fmt.Printf("⛔️ 任务已中止: %v。总耗时: %v\n", runErr, time.Since(start))
	default:
		fmt.Printf("💥 任务失败: %v。总耗时: %v\n", runErr, time.Since(start))
	}
	if res != nil {
		if r := res.Run; r != nil {
			fmt.Printf("Run %s | %s (%s) | %d 轮，模型 %d 次，工具请求 %d 次（失败 %d，拒绝 %d，未执行 %d）\n", r.ID, r.Status, r.Reason, r.Turns, r.ModelCount, r.ToolCount, r.ToolErrors, r.Denied, r.ToolSkipped)
			fmt.Printf("产物验证: %s（%d 次）\n", r.Verification, r.Checks)
			fmt.Printf("本次 Token: %s", r.Availability)
			if r.Input != nil {
				fmt.Printf(" | Input %d", *r.Input)
			}
			if r.Output != nil {
				fmt.Printf(" | Output %d", *r.Output)
			}
			if r.Cost != nil {
				fmt.Printf(" | 估算 ¥%.6f", *r.Cost)
			}
			fmt.Println()
		}
		if res.Usage.PromptTokens != 0 || res.Usage.CompletionTokens != 0 {
			fmt.Printf("Session 累计已记录 Token: Input %d, Output %d\n", res.Usage.PromptTokens, res.Usage.CompletionTokens)
		}
	}
	fmt.Println("==================================================")

	if runErr != nil {
		os.Exit(1)
	}
}

// mcpToolList 把 []tools.BaseTool 适配成 RegisterAll 需要的注册接口。
type mcpToolList []tools.BaseTool

func (l *mcpToolList) Register(t tools.BaseTool) {
	*l = append(*l, t)
}

// splitCommands 按逗号拆分多个 MCP server 命令。
func splitCommands(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// splitArgs 按空白拆分单个命令为可执行文件 + 参数（支持引号内的空格参数）。
func splitArgs(s string) []string {
	var parts []string
	var current strings.Builder
	inQuote := false
	var quote byte
	flush := func() {
		if current.Len() > 0 {
			parts = append(parts, current.String())
			current.Reset()
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '"' || c == '\'':
			if inQuote && c == quote {
				inQuote = false
			} else if !inQuote {
				inQuote = true
				quote = c
			} else {
				current.WriteByte(c)
			}
		case (c == ' ' || c == '\t') && !inQuote:
			flush()
		default:
			current.WriteByte(c)
		}
	}
	flush()
	return parts
}
