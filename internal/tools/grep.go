package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

// GrepTool 在工作区内按正则搜索文件内容，返回 file:line: 内容 格式。
// 比 bash grep 安全：路径参数经过越界校验，输出超限自动落盘。
type GrepTool struct {
	workDir string
}

func NewGrepTool(workDir string) *GrepTool {
	return &GrepTool{workDir: workDir}
}

func (t *GrepTool) Name() string { return "grep" }

func (t *GrepTool) Spec() ToolSpec { return ToolSpec{SideEffect: false} }

func (t *GrepTool) Meta() schema.ToolMeta {
	return schema.ToolMeta{
		SideEffect: schema.SideEffectRead,
		Timeout:    10 * time.Second,
		Idempotent: true,
	}
}

func (t *GrepTool) Definition() schema.ToolDefinition {
	return schema.ToolDefinition{
		Name:        t.Name(),
		Description: "在工作区内按正则表达式搜索文件内容，返回 file:line: 内容 格式，适合代码定位。比 bash grep 更安全：路径经过越界校验，超限自动落盘。",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"pattern": map[string]interface{}{
					"type":        "string",
					"description": "正则表达式，如 func NewFoo|type Foo struct",
				},
				"path": map[string]interface{}{
					"type":        "string",
					"description": "搜索根目录或文件，相对工作区路径。省略则搜索整个工作区。",
				},
				"include": map[string]interface{}{
					"type":        "string",
					"description": "文件名 glob 过滤，如 *.go 或 *.md。省略则搜索所有文件。",
				},
				"ignore_case": map[string]interface{}{
					"type":        "boolean",
					"description": "为 true 时大小写不敏感，默认 false。",
				},
			},
			"required": []string{"pattern"},
		},
	}
}

type grepArgs struct {
	Pattern    string `json:"pattern"`
	Path       string `json:"path"`
	Include    string `json:"include"`
	IgnoreCase bool   `json:"ignore_case"`
}

func (t *GrepTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	var input grepArgs
	if err := json.Unmarshal(args, &input); err != nil {
		return "", errkind.Wrap(errkind.InvalidArgs, fmt.Errorf("参数解析失败: %w", err))
	}
	if strings.TrimSpace(input.Pattern) == "" {
		return "", errkind.Errorf(errkind.InvalidArgs, "pattern 不能为空")
	}

	patStr := input.Pattern
	if input.IgnoreCase {
		patStr = "(?i)" + patStr
	}
	re, err := regexp.Compile(patStr)
	if err != nil {
		return "", errkind.Errorf(errkind.InvalidArgs, "无效正则: %v", err)
	}

	// 确定搜索根目录
	searchRoot := t.workDir
	if input.Path != "" {
		searchRoot, err = ResolveInWorkDir(t.workDir, input.Path)
		if err != nil {
			return "", err
		}
	}

	var results strings.Builder
	matchCount := 0

	walkErr := filepath.WalkDir(searchRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // 跳过无法访问的目录
		}
		if d.IsDir() {
			// 跳过隐藏目录（.git/.claw 等）
			if strings.HasPrefix(d.Name(), ".") && path != searchRoot {
				return filepath.SkipDir
			}
			return nil
		}
		// glob 过滤
		if input.Include != "" {
			matched, err := filepath.Match(input.Include, d.Name())
			if err != nil {
				return errkind.Errorf(errkind.InvalidArgs, "include 格式无效: %v", err)
			}
			if !matched {
				return nil
			}
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		hits, err := grepFile(path, re)
		if err != nil {
			return nil // 跳过不可读文件（二进制等）
		}
		rel, _ := filepath.Rel(t.workDir, path)
		for _, hit := range hits {
			fmt.Fprintf(&results, "%s:%d: %s\n", rel, hit.line, hit.text)
			matchCount++
		}
		return nil
	})

	if walkErr != nil {
		return "", errkind.Wrap(errkind.Internal, walkErr)
	}

	if matchCount == 0 {
		return "（无匹配结果）", nil
	}
	return results.String(), nil
}

type grepHit struct {
	line int
	text string
}

// grepFile 逐行扫描文件，返回命中行的行号与内容。
// 遇到二进制内容（含 NUL 字节）时提前返回空切片。
func grepFile(path string, re *regexp.Regexp) ([]grepHit, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var hits []grepHit
	scanner := bufio.NewScanner(f)
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		text := scanner.Text()
		// 二进制检测：含 NUL 则跳过整文件
		if strings.ContainsRune(text, 0) {
			return nil, nil
		}
		if re.MatchString(text) {
			hits = append(hits, grepHit{line: lineNum, text: text})
		}
	}
	return hits, scanner.Err()
}
