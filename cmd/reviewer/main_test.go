package main

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/policy"
)

// 只读审查策略：读与只读命令放行，写与执行一律拒绝。
func TestReadOnlyPolicy(t *testing.T) {
	cases := []struct {
		name string
		tool string
		args string
		want policy.Decision
	}{
		{"读文件", "read_file", `{"path":"a.go"}`, policy.Allow},
		{"列目录", "bash", `{"command":"ls -la"}`, policy.Allow},
		{"递归搜索", "bash", `{"command":"grep -rn TODO ."}`, policy.Allow},
		{"查看提交", "bash", `{"command":"git log --oneline"}`, policy.Allow},
		{"删除", "bash", `{"command":"rm -rf build"}`, policy.Deny},
		{"重定向写入", "bash", `{"command":"echo hi > out.txt"}`, policy.Deny},
		{"原地编辑", "bash", `{"command":"sed -i s/a/b/ f.txt"}`, policy.Deny},
		{"写文件工具", "write_file", `{"path":"x","content":"y"}`, policy.Deny},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := readOnlyPolicy(context.Background(), policy.Call{
				Tool:      tc.tool,
				Arguments: json.RawMessage(tc.args),
			})
			if got.Decision != tc.want {
				t.Fatalf("%s %s 判定 = %s，期望 %s（理由: %s）", tc.tool, tc.args, got.Decision, tc.want, got.Reason)
			}
		})
	}
}
