package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/engine"
	"github.com/caogenwang/go-tiny-claw/internal/observability"
	"github.com/caogenwang/go-tiny-claw/internal/provider"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

func main() {
	// 1. 命令行参数解析
	promptPtr := flag.String("prompt", "", "要交给 Agent 执行的任务描述")
	workDirPtr := flag.String("dir", ".", "Agent 运行的工作区目录路径 (默认为当前目录)")
	sessionPtr := flag.String("session", "cli_default_session", "指定会话 ID，支持断点续传")
	baseURLPtr := flag.String("base-url", "", "OpenAI 兼容端点；留空则读 CLAW_BASE_URL，再缺省为智谱。本地 LM Studio 用 http://localhost:1234/v1")
	modelPtr := flag.String("model", "", "模型名；留空则读 CLAW_MODEL，再缺省为 glm-4.5-air")
	planPtr := flag.Bool("plan", true, "开启 Plan Mode（强制外部化 PLAN.md / TODO.md）")
	thinkingPtr := flag.Bool("thinking", false, "请求模型先输出思考过程")
	flag.Parse()

	if *promptPtr == "" {
		fmt.Println("用法: go-tiny-claw -prompt \"你的任务描述\" [-dir /path/to/workdir] [-session session_id]")
		fmt.Println("      [-base-url http://localhost:1234/v1 -model qwen2.5-coder-7b-instruct-mlx]")
		os.Exit(1)
	}

	// 解析工作区绝对路径
	workDir, err := filepath.Abs(*workDirPtr)
	if err != nil {
		log.Fatalf("解析工作区路径失败: %v", err)
	}

	fmt.Println("==================================================")
	fmt.Printf("🚀 启动 go-tiny-claw CLI 引擎...\n")
	fmt.Printf("📁 锁定工作区: %s\n", workDir)
	fmt.Println("==================================================")

	// 2. 初始化核心基础服务
	ep, err := provider.ResolveEndpoint(*baseURLPtr, *modelPtr, "")
	if err != nil {
		log.Fatalf("解析模型端点失败: %v", err)
	}
	modelName := ep.Model
	var realProvider provider.LLMProvider = provider.NewOpenAICompatibleProvider(ep.BaseURL, ep.APIKey, ep.Model)

	// 获取持久化 Session：同一 -session 再次运行会接着写同一份事件日志（U2）
	sessPath := filepath.Join(workDir, ".claw", "sessions", *sessionPtr+".jsonl")
	sess, resuming, err := session.OpenOrStart(sessPath, *sessionPtr, workDir, modelName)
	if err != nil {
		log.Fatalf("打开会话失败: %v", err)
	}
	defer sess.Close()
	if resuming {
		fmt.Printf("♻️  续跑已有会话: %s\n", sessPath)
	} else {
		fmt.Printf("🆕 新建会话: %s\n", sessPath)
	}

	// 【全息监控装配】：用 Cost Tracker 将真实大脑包裹起来
	trackedProvider := observability.NewCostTracker(realProvider, modelName)

	// 3. 初始化工具与执行层
	registry := tools.NewRegistry()
	registry.Register(tools.NewReadFileTool(workDir))
	registry.Register(tools.NewWriteFileTool(workDir))
	registry.Register(tools.NewBashTool(workDir))
	registry.Register(tools.NewEditFileTool(workDir))

	// 在 CLI 模式下，我们默认开启 YOLO 模式（全权信任本地执行），
	// 因此这里暂时不挂载 Feishu 审批 Middleware。

	// 4. 初始化核心引擎 (组装器内部会自动加载 Composer, Compactor, Recovery, Reminders)
	eng := engine.NewAgentEngine(trackedProvider, registry, *thinkingPtr, *planPtr)

	// 【全息追踪装配】：初始化链路追踪 Root Span
	ctx, rootSpan := observability.StartSpan(context.Background(), "CLI.TaskRun")
	rootSpan.AddAttribute("Prompt", *promptPtr)
	defer func() {
		rootSpan.EndSpan()
		_ = observability.ExportTraceToFile(rootSpan, workDir, sess.ID)
	}()

	// 5. 初始化彩色终端输出器
	reporter := engine.NewTerminalReporter()

	fmt.Printf("\n🎯 收到任务: %s\n\n", *promptPtr)

	// 将用户的 Prompt 压入 Session 记忆
	// 6. 发起冲锋：启动 Main Loop！
	err = eng.Run(ctx, sess, *promptPtr, reporter)
	if err != nil {
		log.Fatalf("\n💥 引擎运行崩溃: %v", err)
	}

	usage, err := sess.Usage()
	if err != nil {
		log.Printf("⚠️ 读取会话用量失败: %v", err)
	}
	cost := observability.CostCNY(modelName, usage.PromptTokens, usage.CompletionTokens)

	fmt.Println("\n==================================================")
	fmt.Printf("✨ 任务圆满结束。总耗时: %v\n", time.Since(rootSpan.StartTime))
	fmt.Printf("💰 Session 累计消耗: ¥%.6f | Token: Input %d, Output %d\n",
		cost, usage.PromptTokens, usage.CompletionTokens)
	fmt.Println("==================================================")
}
