package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

// GlobTool 按 glob 模式匹配工作区内的文件路径，返回相对路径列表。
// 比 bash find 安全：路径经越界校验，隐藏目录默认跳过。
type GlobTool struct {
	workDir string
}

func NewGlobTool(workDir string) *GlobTool {
	return &GlobTool{workDir: workDir}
}

func (t *GlobTool) Name() string { return "glob" }

func (t *GlobTool) Spec() ToolSpec { return ToolSpec{SideEffect: false} }

func (t *GlobTool) Meta() schema.ToolMeta {
	return schema.ToolMeta{
		SideEffect: schema.SideEffectRead,
		Timeout:    10 * time.Second,
		Idempotent: true,
	}
}

func (t *GlobTool) Definition() schema.ToolDefinition {
	return schema.ToolDefinition{
		Name:        t.Name(),
		Description: "按 glob 模式匹配工作区内的文件路径，返回相对路径列表。用于在 grep 前先定位文件范围，或查找某类文件（如所有 *_test.go）。",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"pattern": map[string]interface{}{
					"type":        "string",
					"description": "glob 模式，如 **/*_test.go 或 internal/*/tool.go。** 匹配任意层级目录。",
				},
				"path": map[string]interface{}{
					"type":        "string",
					"description": "搜索根目录，相对工作区路径。省略则从工作区根开始。",
				},
			},
			"required": []string{"pattern"},
		},
	}
}

type globArgs struct {
	Pattern string `json:"pattern"`
	Path    string `json:"path"`
}

func (t *GlobTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	var input globArgs
	if err := json.Unmarshal(args, &input); err != nil {
		return "", errkind.Wrap(errkind.InvalidArgs, fmt.Errorf("参数解析失败: %w", err))
	}
	if strings.TrimSpace(input.Pattern) == "" {
		return "", errkind.Errorf(errkind.InvalidArgs, "pattern 不能为空")
	}

	searchRoot := t.workDir
	if input.Path != "" {
		var err error
		searchRoot, err = ResolveInWorkDir(t.workDir, input.Path)
		if err != nil {
			return "", err
		}
	}

	var matches []string
	err := filepath.WalkDir(searchRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") && path != searchRoot {
				return filepath.SkipDir
			}
			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		rel, _ := filepath.Rel(t.workDir, path)
		// 支持 ** 语义：把模式中的 ** 展开为对完整相对路径的匹配，
		// 也对文件名单独匹配（兼容无路径的简单模式如 *.go）。
		if globMatch(input.Pattern, rel) {
			matches = append(matches, rel)
		}
		return nil
	})
	if err != nil {
		return "", errkind.Wrap(errkind.Internal, err)
	}

	if len(matches) == 0 {
		return "（无匹配文件）", nil
	}
	return strings.Join(matches, "\n"), nil
}

// globMatch 实现支持 ** 的 glob 匹配：
//   - 先尝试 filepath.Match(pattern, path)（标准 glob）
//   - 若 pattern 含 **，把 ** 替换为固定段数依次尝试，或直接匹配路径尾部
func globMatch(pattern, path string) bool {
	// 标准 glob 先试（处理简单 *.go 等）
	if m, err := filepath.Match(pattern, path); err == nil && m {
		return true
	}
	// 也对文件名单独匹配
	if m, err := filepath.Match(pattern, filepath.Base(path)); err == nil && m {
		return true
	}
	// ** 语义：按 / 拆分 pattern，逐段尝试匹配 path 的子路径
	if strings.Contains(pattern, "**") {
		return doubleStarMatch(strings.Split(pattern, "/"), strings.Split(filepath.ToSlash(path), "/"))
	}
	return false
}

// doubleStarMatch 递归匹配含 ** 的 glob 模式段。
func doubleStarMatch(pats, parts []string) bool {
	for i, p := range pats {
		if p == "**" {
			// ** 匹配零到多个目录段
			rest := pats[i+1:]
			for j := 0; j <= len(parts); j++ {
				if doubleStarMatch(rest, parts[j:]) {
					return true
				}
			}
			return false
		}
		if len(parts) == 0 {
			return false
		}
		m, err := filepath.Match(p, parts[0])
		if err != nil || !m {
			return false
		}
		parts = parts[1:]
	}
	return len(parts) == 0
}
