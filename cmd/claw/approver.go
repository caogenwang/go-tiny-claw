package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/caogenwang/go-tiny-claw/internal/policy"
)

// stdinApprover 是 CLI 的审批通道：策略返回 Ask 时，从 in 读一行，y/yes 放行，其余拒绝。
// 提示与理由写到 out。它是 policy.Approver 的一个实现——与飞书卡片并列的第二种通道，
// 让 CLI 业务只要让策略返回 Ask 就能拿到人工审批，而不必默认按拒绝处理。
func stdinApprover(in io.Reader, out io.Writer) policy.Approver {
	return func(_ context.Context, call policy.Call, reason string) (bool, string) {
		fmt.Fprintf(out, "\n[需要审批] 工具 %s，参数 %s\n理由: %s\n放行本次调用? [y/N] ",
			call.Tool, string(call.Arguments), reason)
		line, _ := bufio.NewReader(in).ReadString('\n')
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes":
			return true, "CLI 人工放行"
		default:
			return false, "CLI 人工拒绝"
		}
	}
}
