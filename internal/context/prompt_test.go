package context

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/business"
)

// 分层顺序由内核固定：L0 在最前，业务三层按 Role → Playbook → Dynamic 追加。
func TestComposeKeepsKernelFirst(t *testing.T) {
	content := Compose(business.State{WorkDir: "/tmp"}, business.PromptLayers{
		Role:     "运维助手",
		Playbook: "遇到高危命令先停下来",
		Dynamic:  func(business.State) string { return "当前是第 0 轮" },
	}).Content

	order := []string{"go-tiny-claw", "运维助手", "遇到高危命令先停下来", "当前是第 0 轮"}
	last := -1
	for _, part := range order {
		idx := strings.Index(content, part)
		if idx < 0 {
			t.Fatalf("缺少 %q:\n%s", part, content)
		}
		if idx < last {
			t.Fatalf("%q 的顺序不对:\n%s", part, content)
		}
		last = idx
	}
}

func TestComposeWithoutLayersKeepsOnlyKernel(t *testing.T) {
	content := Compose(business.State{WorkDir: "/tmp"}, business.PromptLayers{}).Content

	if !strings.Contains(content, "核心纪律") {
		t.Fatalf("缺少 L0 硬规则:\n%s", content)
	}
	for _, section := range []string{"# 角色", "# 行动手册", "# 当前上下文"} {
		if strings.Contains(content, section) {
			t.Fatalf("空层不应产生 %q 小节", section)
		}
	}
}

// AGENTS.md 与技能由业务决定要不要读，内核不认识它们。
func TestLoadProjectContext(t *testing.T) {
	dir := t.TempDir()
	if got := LoadProjectContext(dir); got != "" {
		t.Fatalf("空目录不应有内容，实际: %q", got)
	}

	guide := "本仓库用 pnpm，禁止 npm install。"
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte(guide), 0o644); err != nil {
		t.Fatalf("准备 AGENTS.md 失败: %v", err)
	}
	if got := LoadProjectContext(dir); !strings.Contains(got, guide) {
		t.Fatalf("未读到 AGENTS.md: %q", got)
	}
}

// LayerTokens 应对各层分别估算，且 L0 对应内核提示、非零。
func TestLayerTokensNonZeroL0(t *testing.T) {
	layers := business.PromptLayers{
		Role:     "运维助手",
		Playbook: "遇到高危命令先停下来",
		Dynamic:  func(business.State) string { return "当前是第 0 轮" },
	}
	l0, l1, l2, l3 := LayerTokens(layers, business.State{WorkDir: "/tmp"})
	if l0 <= 0 {
		t.Fatalf("L0 token 估算应 > 0，实际: %d", l0)
	}
	if l1 <= 0 || l2 <= 0 || l3 <= 0 {
		t.Fatalf("各层 token 估算应 > 0: l1=%d l2=%d l3=%d", l1, l2, l3)
	}
	// L0 应当是最大的层（内核提示最长）
	if l0 < l3 {
		t.Fatalf("L0(%d) 应不小于 L3(%d)", l0, l3)
	}
}

// 空层应估算为 0 token。
func TestLayerTokensEmptyLayers(t *testing.T) {
	l0, l1, l2, l3 := LayerTokens(business.PromptLayers{}, business.State{})
	if l0 <= 0 {
		t.Fatalf("L0 即使业务层为空也应 > 0，实际: %d", l0)
	}
	if l1 != 0 || l2 != 0 || l3 != 0 {
		t.Fatalf("空业务层各层应为 0: l1=%d l2=%d l3=%d", l1, l2, l3)
	}
}

// AGENTS.md 只进「标题 + 首句」的索引，正文不进系统提示。
func TestSummarizeMarkdownKeepsFirstSentenceOnly(t *testing.T) {
	in := "# 标题\n\n第一句。第二句被丢。\n\n## 子标题\n\n又一段。继续也丢。\n"
	got := summarizeMarkdown(in)

	for _, want := range []string{"# 标题", "第一句。", "## 子标题", "又一段。"} {
		if !strings.Contains(got, want) {
			t.Fatalf("缺少 %q:\n%s", want, got)
		}
	}
	for _, no := range []string{"第二句被丢", "继续也丢"} {
		if strings.Contains(got, no) {
			t.Fatalf("不应保留 %q:\n%s", no, got)
		}
	}
}
