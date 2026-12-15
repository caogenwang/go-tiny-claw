// Command reviewer 是第三个业务：只读代码审查。
//
// 它与 claw（本地全开）、agentops（高危审批）都不同：工具只有 read_file 与 bash，
// 策略只放行只读命令。接入它不需要改内核一行——三个注册点就是全部。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	ctxpkg "github.com/caogenwang/go-tiny-claw/internal/context"
	"github.com/caogenwang/go-tiny-claw/internal/engine"
	"github.com/caogenwang/go-tiny-claw/internal/harness"
	"github.com/caogenwang/go-tiny-claw/internal/observability"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/provider"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/skills"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

func main() {
	promptPtr := flag.String("prompt", "", "要审查的任务描述")
	workDirPtr := flag.String("dir", ".", "被审查代码所在目录")
	sessionPtr := flag.String("session", "review_default_session", "会话 ID，支持断点续传")
	baseURLPtr := flag.String("base-url", "", "OpenAI 兼容端点；留空则读 CLAW_BASE_URL")
	modelPtr := flag.String("model", "", "模型名；留空则读 CLAW_MODEL")
	maxTurnsPtr := flag.Int("max-turns", engine.DefaultMaxTurns, "轮数上限")
	flag.Parse()

	if *promptPtr == "" {
		fmt.Println("用法: reviewer -prompt \"审查任务\" [-dir /path/to/repo]")
		os.Exit(1)
	}

	workDir, err := filepath.Abs(*workDirPtr)
	if err != nil {
		log.Fatalf("解析工作区失败: %v", err)
	}

	ep, err := provider.ResolveEndpoint(*baseURLPtr, *modelPtr, "")
	if err != nil {
		log.Fatalf("解析模型端点失败: %v", err)
	}

	fmt.Println("==================================================")
	fmt.Printf("🔍 启动只读代码审查 (reviewer)\n📁 工作区: %s\n", workDir)
	fmt.Println("==================================================")

	start := time.Now()
	catalog, issues, err := skills.Build(skills.Workspace(workDir))
	if err != nil {
		log.Fatalf("加载技能目录失败: %v", err)
	}
	for _, issue := range issues {
		log.Printf("跳过无效技能: %v", issue)
	}
	res, runErr := harness.Run(context.Background(), reviewerBusiness(), harness.Options{
		Skills: catalog,

		WorkDir:   workDir,
		Model:     ep.Model,
		Provider:  provider.NewOpenAICompatibleProvider(ep.BaseURL, ep.APIKey, ep.Model),
		SessionID: *sessionPtr,
		Prompt:    *promptPtr,
		Reporter:  engine.NewTerminalReporter(),
		MaxTurns:  *maxTurnsPtr,
		OnSession: func(sess *session.Session, resumed bool) {
			if resumed {
				fmt.Printf("♻️  续跑会话 %s\n", sess.Path())
			} else {
				fmt.Printf("🆕 新建会话 %s\n", sess.Path())
			}
		},
	})
	if res != nil {
		defer res.Session.Close()
	}

	fmt.Println("\n==================================================")
	if runErr != nil {
		fmt.Printf("💥 审查结束: %v。总耗时: %v\n", runErr, time.Since(start))
	} else {
		fmt.Printf("✨ 审查结束。总耗时: %v\n", time.Since(start))
	}
	if res != nil {
		cost := observability.CostCNY(ep.Model, res.Usage.PromptTokens, res.Usage.CompletionTokens)
		fmt.Printf("💰 累计消耗: ¥%.6f | Token: Input %d, Output %d\n",
			cost, res.Usage.PromptTokens, res.Usage.CompletionTokens)
	}
	fmt.Println("==================================================")

	if runErr != nil {
		os.Exit(1)
	}
}

// reviewerBusiness 是只读审查业务：能读、能跑只读命令，不能改。
func reviewerBusiness() business.Business {
	return business.Business{
		Name: "reviewer",
		Tools: func(workDir string) []tools.BaseTool {
			return []tools.BaseTool{
				tools.NewReadFileTool(workDir),
				tools.NewBashTool(workDir),
			}
		},
		Prompt: business.PromptLayers{
			Role:     "代码审查助手。只读，不修改任何文件。",
			Playbook: reviewPlaybook,
			Dynamic: func(state business.State) string {
				return ctxpkg.LoadProjectGuide(state.WorkDir)
			},
		},
		Policy: readOnlyPolicy,
	}
}

const reviewPlaybook = `
# 审查方法
1. 先读后评：任何结论都要先 read_file 或只读命令确认，禁止猜测。
2. 每条意见给出 file:line 与具体理由，不要泛泛而谈。
3. 只读：不写文件、不执行会改动工作区的命令。需要跑命令时只用 grep/find/cat 这类只读命令。
4. 结尾按严重程度排序，先列必须修的，再列建议。
`

// readOnlyPolicy 只放行只读能力：read_file 与只读 bash，其余一律拒绝。
func readOnlyPolicy(_ context.Context, call policy.Call) policy.Verdict {
	switch call.Tool {
	case "read_file":
		return policy.Verdict{Decision: policy.Allow}
	case "bash":
		var args struct {
			Command string `json:"command"`
		}
		if err := json.Unmarshal(call.Arguments, &args); err != nil {
			return policy.Verdict{Decision: policy.Deny, Reason: "无法解析命令参数"}
		}
		if isReadOnlyCommand(args.Command) {
			return policy.Verdict{Decision: policy.Allow}
		}
		return policy.Verdict{Decision: policy.Deny, Reason: "审查模式只读：这条命令可能改动工作区，已拒绝"}
	default:
		return policy.Verdict{Decision: policy.Deny, Reason: "审查模式只读：未提供这项能力"}
	}
}

// readOnlyPrefixes 是允许的只读命令前缀。
var readOnlyPrefixes = []string{
	"ls", "cat", "grep", "find", "head", "tail", "wc", "pwd", "which", "file", "stat", "tree",
	"sed -n", "awk", "git log", "git show", "git diff", "git status", "git blame",
}

// readOnlyDeny 是命令里出现即拒绝的片段：它们会写工作区。
var readOnlyDeny = []string{">", "rm ", "mv ", "cp ", "touch ", "mkdir ", "rmdir ", "sed -i", "tee ", "chmod ", "chown ", "dd ", "truncate ", "ln -"}

// isReadOnlyCommand 判断一条命令是否只读。它是启发式：先排除写操作片段，再看前缀白名单。
func isReadOnlyCommand(command string) bool {
	cmd := strings.TrimSpace(command)
	if cmd == "" {
		return false
	}
	for _, bad := range readOnlyDeny {
		if strings.Contains(cmd, bad) {
			return false
		}
	}
	for _, prefix := range readOnlyPrefixes {
		if cmd == prefix || strings.HasPrefix(cmd, prefix+" ") {
			return true
		}
	}
	return false
}
