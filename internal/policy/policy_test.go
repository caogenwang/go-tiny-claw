package policy

import (
	"context"
	"testing"
)

// 默认策略是内核的安全底线：删掉业务策略后，有副作用的调用必须停下来。
func TestDefaultDeniesSideEffects(t *testing.T) {
	if v := Default(context.Background(), Call{Tool: "read_file"}); v.Decision != Allow {
		t.Fatalf("只读工具默认 %q，期望 %q", v.Decision, Allow)
	}

	v := Default(context.Background(), Call{Tool: "bash", SideEffect: true})
	if v.Decision != Deny {
		t.Fatalf("有副作用的工具默认 %q，期望 %q", v.Decision, Deny)
	}
	if v.Reason == "" {
		t.Fatal("拒绝必须带理由：模型要靠它换策略")
	}
}

// 未知工具不归策略拦：registry 会以 invalid_args 报出，分类不能串。
func TestDefaultPassesUnknownToolToRegistry(t *testing.T) {
	if v := Default(context.Background(), Call{Tool: "nope"}); v.Decision != Allow {
		t.Fatalf("未知工具默认 %q，期望交给 registry 报 invalid_args", v.Decision)
	}
}

func TestAllowAll(t *testing.T) {
	if v := AllowAll(context.Background(), Call{Tool: "bash", SideEffect: true}); v.Decision != Allow {
		t.Fatalf("AllowAll 判为 %q", v.Decision)
	}
}
