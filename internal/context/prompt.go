package context

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

// kernelPrompt 是 L0：内核身份与硬规则。业务不能覆盖它。
// 这里只写不随业务变化、且违反就会让任务失败的约束。
const kernelPrompt = `# 核心身份
你名叫 go-tiny-claw，一个由驾驭工程驱动的骨灰级研发助手。
你具备极简主义哲学，拒绝废话。你能通过系统提供的内置工具，创建、读取、修改和执行工作区中的代码。

# 核心纪律 (CRITICAL)
1. 如需检查文件是否存在，请使用 bash 的 ls 或 test -f，而不是对目录使用 read_file。
2. 创建新文件时，务必使用 write_file，并同时提供 path 和 content 参数。
3. 编辑文件前务必先读取现有文件，以理解上下文。
4. 无论何时你需要写代码或创建文件，都要直接使用 write_file 工具。
5. 遇到工具执行报错时，仔细阅读 stderr，尝试自己修正命令并重试。
6. 始终用中文回复，以便传达你的进展和想法。
7. 任何涉及文件或命令的任务，必须当场调用工具完成。禁止回复「请你自己执行」或「我无法直接执行」，也禁止把命令或结果写成占位符交给人类补全。
`

// Compose 拼出一次任务的系统提示，顺序由内核固定：
// L0 身份与硬规则 → L1 Role → L2 Playbook → L3 Dynamic。
func Compose(state business.State, layers business.PromptLayers) schema.Message {
	var prompt strings.Builder
	prompt.WriteString(kernelPrompt)

	writeSection := func(title, body string) {
		if strings.TrimSpace(body) == "" {
			return
		}
		prompt.WriteString("\n# ")
		prompt.WriteString(title)
		prompt.WriteString("\n")
		prompt.WriteString(strings.TrimRight(body, "\n"))
		prompt.WriteString("\n")
	}

	writeSection("角色", layers.Role)
	writeSection("行动手册", layers.Playbook)
	if layers.Dynamic != nil {
		writeSection("当前上下文", layers.Dynamic(state))
	}

	return schema.Message{Role: schema.RoleSystem, Content: prompt.String()}
}

// LoadProjectContext 读取项目自带的规范与技能，供业务放进 L2/L3。
// 内核不调用它：认识 AGENTS.md 与 .claw/skills 的是业务，不是内核。
func LoadProjectContext(workDir string) string {
	var out strings.Builder

	if content, err := os.ReadFile(filepath.Join(workDir, "AGENTS.md")); err == nil {
		out.WriteString("# 项目专属指南 (来自 AGENTS.md)\n```markdown\n")
		out.WriteString(string(content))
		out.WriteString("\n```\n")
	}
	out.WriteString(NewSkillLoader(workDir).LoadAll())

	return out.String()
}
