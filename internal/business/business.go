// Package business 描述「一个业务怎么接入内核」。
//
// 业务只提供三样东西：能做什么（工具）、怎么说话（分层提示）、允许什么（策略）。
// 除此之外业务代码不进入内核——内核只认这三个注册点，不认识任何具体业务的说法。
package business

import (
	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/skills"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

// State 是拼接动态提示时可见的运行状态。
type State struct {
	// WorkDir 是本次任务锁定的工作区。
	WorkDir string
	// Turn 是当前轮次，会话开始时为 0。
	Turn int
}

// PromptLayers 是业务可覆盖的三层提示，L0（内核身份与硬规则）不在其中。
// 分层结构与拼接顺序由内核决定：业务只提供内容，改不了层怎么拼、也改不了 L0。
type PromptLayers struct {
	// Role 是 L1：这个 agent 是谁。
	Role string
	// Playbook 是 L2：静态方法与技能正文。
	Playbook string
	// SkillBindings identifies the instructions included in Playbook for this run.
	SkillBindings []skills.Binding
	// Dynamic 是 L3：随运行状态变化的内容，可为 nil。
	Dynamic func(State) string
}

// Business 是一个业务提供的全部内容。
type Business struct {
	// Name 用于日志与归因。
	Name string
	// Tools 按工作区构造工具集合。用工厂而不是切片，是因为工具的路径边界在装配时才确定。
	Tools func(workDir string) []tools.BaseTool
	// Prompt 是业务的分层提示。
	Prompt PromptLayers
	// Policy 决定调用是否允许执行；为 nil 时内核默认拒绝有副作用的工具。
	Policy policy.Func
	// EnableSubagent 为真时注册 spawn_subagent 工具。
	EnableSubagent bool
}
