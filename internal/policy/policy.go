// Package policy 决定一次工具调用是否允许执行。
//
// 内核默认策略是「有副作用的调用一律拒绝」：业务必须显式授予能力。
// 反过来（默认放行、危险项列黑名单）会让新业务一上手就拥有全部权限，
// 而且黑名单永远漏项——删除全部业务策略后，写与执行必须自动停下来。
package policy

import (
	"context"
	"encoding/json"
)

// Decision 是一次判定的结果。
type Decision string

const (
	// Allow 放行。
	Allow Decision = "allow"
	// Deny 拒绝，理由经 tool/result 回到模型。
	Deny Decision = "deny"
	// Ask 需要人工审批。审批通道接入前按拒绝处理，不放行没人批准的请求。
	Ask Decision = "ask"
)

// Call 是一次待判定的调用。
type Call struct {
	// ID 是这次调用的标识，审批等需要回指的场景用它。
	ID string
	// Tool 是工具名。
	Tool string
	// SideEffect 由内核按工具声明填入，业务不得改写——否则「默认拒绝」可以被绕过。
	SideEffect bool
	// Known 表示工具已注册。
	Known bool
	// Arguments 是模型给出的原始参数，供策略做更细的判定。
	Arguments json.RawMessage
}

// Verdict 是判定结果及其理由。理由会经 tool/result 回到模型，模型据此换策略。
type Verdict struct {
	Decision Decision
	Reason   string
}

// Approver 回答一次 Ask 判定：是否放行，以及回给模型与审计的理由。
// 它是审批通道的实现位——CLI 从 stdin 问、机器人发卡片问，都实现本类型；
// 内核只在策略返回 Ask 且装配了 Approver 时调用它，未装配时仍按拒绝处理。
type Approver func(ctx context.Context, call Call, reason string) (allowed bool, reply string)

// Func 是业务提供的策略。它只读调用本身，不读写会话以外的状态。
type Func func(ctx context.Context, call Call) Verdict

// Default 是内核默认策略：只读工具放行，有副作用的一律拒绝。
// 未知工具不在这里拦：registry 会以 invalid_args 报出，策略不冒充工具校验。
func Default(_ context.Context, call Call) Verdict {
	if call.SideEffect {
		return Verdict{Decision: Deny, Reason: "内核默认拒绝有副作用的工具；这项能力必须由业务策略显式授予"}
	}
	return Verdict{Decision: Allow}
}

// AllowAll 放行一切，供完全信任本地执行的入口（CLI、离线跑分）显式选用。
// 选了它就等于声明「这里没有需要保护的边界」，必须写在装配处而不是默认值里。
func AllowAll(context.Context, Call) Verdict {
	return Verdict{Decision: Allow}
}
