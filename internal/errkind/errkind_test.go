package errkind

import (
	"errors"
	"fmt"
	"io/fs"
	"testing"
)

// TestClosedSet 保证闭集与文档 §2.4 同步：多一个、少一个都要改文档。
func TestClosedSet(t *testing.T) {
	want := []Kind{
		InvalidArgs, NotFound, Denied, Timeout, Canceled, ExitCode,
		RateLimit, Auth, ContextOverflow, Network, Internal,
	}
	for _, k := range want {
		if !k.Valid() {
			t.Fatalf("%q 应当属于闭集", k)
		}
	}
	for _, k := range []Kind{"", "boom", "Invalid_Args"} {
		if k.Valid() {
			t.Fatalf("%q 不应属于闭集", k)
		}
	}
}

func TestOf(t *testing.T) {
	if got := Of(nil); got != "" {
		t.Fatalf("nil 错误的类别 = %q，期望空", got)
	}
	if got := Of(Errorf(Timeout, "慢了")); got != Timeout {
		t.Fatalf("带分类错误的类别 = %q，期望 %q", got, Timeout)
	}

	wrapped := fmt.Errorf("外层包装: %w", Errorf(Denied, "越权"))
	if got := Of(wrapped); got != Denied {
		t.Fatalf("包装后类别 = %q，期望 %q", got, Denied)
	}
	// 未分类的错误必须落到 Internal，否则「不该失败的东西失败了」与预期失败无法区分。
	if got := Of(errors.New("boom")); got != Internal {
		t.Fatalf("未分类错误的类别 = %q，期望 %q", got, Internal)
	}
}

func TestKindFS(t *testing.T) {
	if got := KindFS(fs.ErrNotExist); got != NotFound {
		t.Fatalf("ErrNotExist → %q，期望 %q", got, NotFound)
	}
	if got := KindFS(fs.ErrPermission); got != Denied {
		t.Fatalf("ErrPermission → %q，期望 %q", got, Denied)
	}
	if got := FromFS(nil); got != nil {
		t.Fatalf("nil 应保持 nil，实际 %v", got)
	}
}
