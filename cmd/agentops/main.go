package main

import (
	"context"
	"log"
	"net/http"
	"os"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	ctxpkg "github.com/caogenwang/go-tiny-claw/internal/context"
	"github.com/caogenwang/go-tiny-claw/internal/engine"
	"github.com/caogenwang/go-tiny-claw/internal/feishu"
	"github.com/caogenwang/go-tiny-claw/internal/harness"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/provider"
	"github.com/caogenwang/go-tiny-claw/internal/skills"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
	"github.com/larksuite/oapi-sdk-go/v3/core/httpserverext"
)

func main() {
	log.Println("🚀 正在启动 go-tiny-claw AgentOps 飞书服务端...")

	if os.Getenv("ZHIPU_API_KEY") == "" || os.Getenv("FEISHU_APP_ID") == "" {
		log.Fatal("❌ 请先导出 ZHIPU_API_KEY 和 飞书相关的环境变量")
	}

	// 1. 设定监控的物理工作区
	workDir, _ := os.Getwd()
	workDir += "/workspace"
	if err := os.MkdirAll(workDir, 0755); err != nil {
		log.Fatalf("无法创建工作区: %v", err)
	}

	modelName := "glm-4.5-air"
	llmProvider := provider.NewZhipuOpenAIProvider(modelName)

	// 2. 每条消息一段独立运行：会话按群隔离（sessionID = chatId），装配交给内核
	runFactory := func(ctx context.Context, sessionID, prompt string, reporter engine.Reporter) error {
		catalog, issues, err := skills.Build(skills.Workspace(workDir))
		if err != nil {
			return err
		}
		for _, issue := range issues {
			log.Printf("跳过无效技能: %v", issue)
		}
		_, err = harness.Run(ctx, opsBusiness(), harness.Options{
			Skills: catalog,

			WorkDir:   workDir,
			Model:     modelName,
			Provider:  llmProvider,
			SessionID: sessionID,
			Prompt:    prompt,
			Reporter:  reporter,
		})
		return err
	}

	// 3. 初始化飞书 Bot 调度中心
	bot := feishu.NewFeishuBotWithFactory(runFactory)
	handler := httpserverext.NewEventHandlerFunc(bot.GetEventDispatcher())

	// 4. 注册 Webhook 路由并启动 HTTP Server
	http.HandleFunc("/webhook/event", handler)

	port := ":48080"
	log.Printf("📡 Webhook 服务已启动，正在监听端口 %s...\n", port)

	err := http.ListenAndServe(port, nil)
	if err != nil {
		log.Fatalf("服务器启动失败: %v", err)
	}
}

// opsBusiness 是运维业务：读随便读，改文件与高危命令必须人工批准。
func opsBusiness() business.Business {
	return business.Business{
		Name: "agentops",
		Tools: func(workDir string) []tools.BaseTool {
			return []tools.BaseTool{
				tools.NewReadFileTool(workDir),
				tools.NewWriteFileTool(workDir),
				tools.NewEditFileTool(workDir),
				tools.NewBashTool(workDir),
			}
		},
		Prompt: business.PromptLayers{
			Dynamic: func(state business.State) string {
				return ctxpkg.LoadProjectGuide(state.WorkDir)
			},
		},
		Policy:         opsPolicy,
		EnableSubagent: true, // 运维排障场景，深度搜索日志是刚需
	}
}

// opsPolicy 把「危险操作需要人工批准」落成策略，使用结构化策略替代原有正则黑名单。
// 判定顺序：bash=Deny，write/edit=Ask（飞书卡片审批），read=Allow，其余有副作用=Deny。
// 审批结果通过 tool/result 回到模型，拒绝也是可解释的失败之一。
func opsPolicy(ctx context.Context, call policy.Call) policy.Verdict {
	// 使用飞书策略：bash 直接拒绝，write/edit 需人工审批，read 放行
	v := policy.FeishuPolicy()(ctx, call)
	if v.Decision != policy.Ask {
		return v
	}

	log.Printf("[Policy] 拦截到需审批操作: %s，触发飞书审批挂起...\n", call.Tool)
	// WaitForApproval 需要 FeishuReporter 特有的 sendMsg，因此从 Context 取专属实例。
	reporter, _ := feishu.ReporterFromContext(ctx).(*feishu.FeishuReporter)
	allowed, reason := feishu.GlobalApprovalMgr.WaitForApproval(call.ID, call.Tool, string(call.Arguments), reporter)
	if !allowed {
		return policy.Verdict{Decision: policy.Deny, Reason: reason}
	}
	return policy.Verdict{Decision: policy.Allow}
}
