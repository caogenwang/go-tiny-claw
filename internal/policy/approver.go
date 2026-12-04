package policy

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// NewAllowAllApprover 返回一个放行所有 Ask 判定的 Approver。
// 供完全信任的本地开发环境使用，不应用于生产或多用户环境。
func NewAllowAllApprover() Approver {
	return func(ctx context.Context, call Call, reason string) (bool, string) {
		return true, "allow-all 策略：自动放行"
	}
}

// NewDenyAllApprover 返回一个拒绝所有 Ask 判定的 Approver。
// 供只读模式或演示环境使用，确保不会产生任何副作用。
func NewDenyAllApprover() Approver {
	return func(ctx context.Context, call Call, reason string) (bool, string) {
		return false, "deny-all 策略：自动拒绝"
	}
}

// InteractiveApprover 从 stdin 读取用户输入，实现人工审批。
// prompter 是提示函数（如终端输出），reader 是读取函数（如从 stdin 读一行）。
// 供 CLI 入口使用。
type InteractiveApprover struct {
	Prompter func(ctx context.Context, call Call, reason string) string
	Reader   func() (string, error)
}

// NewInteractiveApprover 创建一个交互式审批器。
// prompter 和 reader 由调用方提供，以便测试时注入 mock。
func NewInteractiveApprover(prompter func(context.Context, Call, string) string, reader func() (string, error)) Approver {
	ia := &InteractiveApprover{
		Prompter: prompter,
		Reader:   reader,
	}
	return ia.Approve
}

func (ia *InteractiveApprover) Approve(ctx context.Context, call Call, reason string) (bool, string) {
	prompt := ia.Prompter(ctx, call, reason)
	fmt.Print(prompt)
	input, err := ia.Reader()
	if err != nil {
		return false, fmt.Sprintf("读取审批输入失败: %v", err)
	}
	input = strings.TrimSpace(strings.ToLower(input))
	switch input {
	case "y", "yes", "允许", "放行":
		return true, "人工审批：放行"
	case "n", "no", "拒绝", "禁止":
		return false, "人工审批：拒绝"
	default:
		return false, fmt.Sprintf("人工审批：无效输入 %q，按拒绝处理", input)
	}
}

// PolicyRule 是基于规则的审批策略的一条规则。
type PolicyRule struct {
	// Name 规则名称，用于审计日志
	Name string
	// Match 判断调用是否匹配本规则
	Match func(Call) bool
	// Decision 匹配时返回的判定
	Decision Decision
	// Reason 判定理由
	Reason string
}

// PolicyApprover 是基于规则的审批器：按顺序检查规则列表，首个匹配的规则决定结果。
// 所有规则都不匹配时默认拒绝。
type PolicyApprover struct {
	Rules []PolicyRule
}

// NewPolicyApprover 创建一个基于规则的审批器。
func NewPolicyApprover(rules []PolicyRule) Approver {
	pa := &PolicyApprover{Rules: rules}
	return pa.Approve
}

func (pa *PolicyApprover) Approve(ctx context.Context, call Call, reason string) (bool, string) {
	for _, rule := range pa.Rules {
		if rule.Match(call) {
			allowed := rule.Decision == Allow
			return allowed, fmt.Sprintf("规则 %q: %s", rule.Name, rule.Reason)
		}
	}
	return false, "无规则匹配，默认拒绝"
}

// --- 常用规则构造函数 ---

// AllowToolRule 放行指定工具名的调用。
func AllowToolRule(name string, tools ...string) PolicyRule {
	toolSet := make(map[string]bool, len(tools))
	for _, t := range tools {
		toolSet[t] = true
	}
	return PolicyRule{
		Name: name,
		Match: func(call Call) bool {
			return toolSet[call.Tool]
		},
		Decision: Allow,
		Reason:   fmt.Sprintf("白名单工具: %v", tools),
	}
}

// DenyCommandPatternRule 拒绝 bash 工具中匹配指定正则的命令。
func DenyCommandPatternRule(name string, patterns ...string) PolicyRule {
	regexps := make([]*regexp.Regexp, len(patterns))
	for i, p := range patterns {
		regexps[i] = regexp.MustCompile(p)
	}
	return PolicyRule{
		Name: name,
		Match: func(call Call) bool {
			if call.Tool != "bash" {
				return false
			}
			var args struct {
				Command string `json:"command"`
			}
			if err := json.Unmarshal(call.Arguments, &args); err != nil {
				return false
			}
			for _, re := range regexps {
				if re.MatchString(args.Command) {
					return true
				}
			}
			return false
		},
		Decision: Deny,
		Reason:   fmt.Sprintf("命中危险命令模式: %v", patterns),
	}
}

// AllowPathPrefixRule 只放行操作指定路径前缀的文件调用。
func AllowPathPrefixRule(name string, prefixes ...string) PolicyRule {
	return PolicyRule{
		Name: name,
		Match: func(call Call) bool {
			if call.Tool != "read_file" && call.Tool != "write_file" && call.Tool != "edit_file" {
				return false
			}
			var args struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal(call.Arguments, &args); err != nil {
				return false
			}
			for _, prefix := range prefixes {
				if strings.HasPrefix(args.Path, prefix) {
					return true
				}
			}
			return false
		},
		Decision: Allow,
		Reason:   fmt.Sprintf("路径前缀白名单: %v", prefixes),
	}
}

// DenyAllRule 拒绝一切，作为规则链末尾的兜底。
func DenyAllRule() PolicyRule {
	return PolicyRule{
		Name:     "deny-all",
		Match:    func(Call) bool { return true },
		Decision: Deny,
		Reason:   "未匹配任何放行规则",
	}
}

// --- 预定义策略组合 ---

// WebServerRules 返回 Web 服务器场景的规则：
// - 禁止 bash exec
// - 禁止 write/edit
// - 允许 read
func WebServerRules() []PolicyRule {
	return []PolicyRule{
		{
			Name:     "deny-exec",
			Match:    func(call Call) bool { return call.Tool == "bash" },
			Decision: Deny,
			Reason:   "Web 环境禁止执行命令",
		},
		{
			Name: "deny-write",
			Match: func(call Call) bool {
				return call.Tool == "write_file" || call.Tool == "edit_file"
			},
			Decision: Deny,
			Reason:   "Web 环境禁止修改文件",
		},
		AllowToolRule("allow-read", "read_file"),
		DenyAllRule(),
	}
}

// FeishuPolicy 返回协作机器人场景的规则：
// - 禁止 bash
// - write/edit 需人工审批（返回 Ask，由外层 Approver 实现审批通道）
// - 允许 read
//
// 注意：本函数返回的是 Func（策略），不是 Approver。
// 协作入口需要同时装配策略（返回 Ask）和审批通道（实现卡片交互）。
func FeishuPolicy() Func {
	return func(ctx context.Context, call Call) Verdict {
		switch call.Tool {
		case "bash":
			return Verdict{Decision: Deny, Reason: "协作环境禁止执行命令"}
		case "write_file", "edit_file":
			return Verdict{Decision: Ask, Reason: fmt.Sprintf("修改文件需人工审批: %s", call.Tool)}
		case "read_file":
			return Verdict{Decision: Allow}
		default:
			if call.SideEffect {
				return Verdict{Decision: Deny, Reason: "协作环境默认拒绝有副作用的工具"}
			}
			return Verdict{Decision: Allow}
		}
	}
}

// CLISafeRules 返回 CLI 场景的规则：
// - bash exec 需交互确认
// - write/edit 需交互确认
// - read 直接放行
//
// 返回的是策略（Func），配合 InteractiveApprover 使用。
func CLISafePolicy() Func {
	return func(ctx context.Context, call Call) Verdict {
		switch call.Tool {
		case "bash":
			return Verdict{Decision: Ask, Reason: "执行命令需确认"}
		case "write_file", "edit_file":
			return Verdict{Decision: Ask, Reason: "修改文件需确认"}
		case "read_file":
			return Verdict{Decision: Allow}
		default:
			if call.SideEffect {
				return Verdict{Decision: Ask, Reason: "有副作用的工具需确认"}
			}
			return Verdict{Decision: Allow}
		}
	}
}
