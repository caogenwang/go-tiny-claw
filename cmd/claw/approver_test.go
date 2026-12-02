package main

import (
	"context"
	"strings"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/policy"
)

// CLI 审批通道：y/yes 放行，其余（含空行、n）拒绝，理由随之不同。
func TestStdinApprover(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		allowed bool
	}{
		{"小写 y", "y\n", true},
		{"大写 YES", "YES\n", true},
		{"带空格 y", "  y  \n", true},
		{"n 拒绝", "n\n", false},
		{"空行拒绝", "\n", false},
		{"乱输入拒绝", "maybe\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			approve := stdinApprover(strings.NewReader(tc.input), &out)
			allowed, reply := approve(context.Background(),
				policy.Call{Tool: "bash", Arguments: []byte(`{"command":"rm -rf x"}`)}, "高危命令")
			if allowed != tc.allowed {
				t.Fatalf("allowed = %v，期望 %v（理由: %s）", allowed, tc.allowed, reply)
			}
			if !strings.Contains(out.String(), "需要审批") {
				t.Fatalf("未打印审批提示: %q", out.String())
			}
		})
	}
}
