package main

import (
	"github.com/caogenwang/go-tiny-claw/internal/business"
	ctxpkg "github.com/caogenwang/go-tiny-claw/internal/context"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

// claw 是本地 CLI 业务：完全信任本地执行，工具全开，不设审批。
// extraTools 是运行时动态追加的工具（如从 MCP server 注册的工具）。
// 它与内核的全部关系就是这三个注册点。
func clawBusiness(planMode bool, extraTools []tools.BaseTool) business.Business {
	return business.Business{
		Name: "claw",
		Tools: func(workDir string) []tools.BaseTool {
			base := []tools.BaseTool{
				tools.NewReadFileTool(workDir),
				tools.NewWriteFileTool(workDir),
				tools.NewBashTool(workDir),
				tools.NewEditFileTool(workDir),
				tools.NewGrepTool(workDir),
				tools.NewGlobTool(workDir),
				tools.NewLoadSkillTool(workDir),
			}
			return append(base, extraTools...)
		},
		Prompt: business.PromptLayers{
			Playbook: planPlaybook(planMode),
			// AGENTS.md 与 .claw/skills 是项目自带的内容，由业务决定要不要读。
			Dynamic: func(state business.State) string {
				return ctxpkg.LoadProjectContext(state.WorkDir)
			},
		},
		Policy:         policy.AllowAll,
		EnableSubagent: true, // CLI 本地开发，全能力开放
	}
}

// planPlaybook 返回 Plan Mode 的行动手册。开着它就要求把计划与进度落到
// PLAN.md / TODO.md，关着则什么都不加——这段内容属于业务，不属于内核。
func planPlaybook(enabled bool) string {
	if !enabled {
		return ""
	}
	return planModePlaybook
}

const planModePlaybook = `
# 长程任务与状态外部化强制规范 (Plan Mode: ON)

!!! 警告：本模式下，你绝对不能依赖自己的短期记忆。你必须将所有的架构思路和执行进度持久化到物理文件中。 !!!

当你收到一条新指令被唤醒时，你必须、且只能按照以下【绝对顺序】执行你的动作：

**[STEP 1: 强制环境嗅探 (Bootstrapping)]**
- 收到指令后，你必须第一时间使用 bash (如: ` + "`ls -la`" + `) 检查当前工作区根目录下是否已经存在 ` + "`PLAN.md`" + ` 和 ` + "`TODO.md`" + `。
- **分支 A (全新任务)**：如果这两个文件不存在，说明这是一个全新的任务。你必须使用 write_file 依次创建它们：
  1. 先创建 ` + "`PLAN.md`" + `，写下你的理解、架构设计、技术选型。
  2. 再创建 ` + "`TODO.md`" + `，拆解出具体的可执行步骤（使用标准的 Markdown Checkbox 格式，如 ` + "`- [ ] 步骤1`" + `）。
- **分支 B (断点续传/任务唤醒)**：如果这两个文件已经存在，**绝对不要覆盖它们！** 这意味着系统刚刚重启，或者人类接管了进度。你必须立即使用 read_file 仔细阅读 ` + "`PLAN.md`" + ` 了解全局目标，并阅读 ` + "`TODO.md`" + ` 寻找第一个未被打勾的 ` + "`- [ ]`" + ` 任务，从那里直接继续干活。

**[STEP 2: 严格的单步执行与实时打勾]**
- 开始执行 ` + "`TODO.md`" + ` 中未完成的任务。
- **强制约束**：每当你通过 write_file 或 bash 真正完成了一个子任务后，你**必须立即停下来**，优先使用 edit_file 工具（或 bash 的 sed 命令），将 ` + "`TODO.md`" + ` 中对应的行修改为 ` + "`- [x]`" + `。
- 绝对不允许“一口气写完所有代码最后再打勾”。做完一步，必须打勾一步！

**[STEP 3: 迷失时的自救]**
- 如果你在执行中遇到了报错，或者不知道下一步该干嘛了，立即使用 read_file 重新读取 ` + "`TODO.md`" + ` 确认自己的位置。
`
