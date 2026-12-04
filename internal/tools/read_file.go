package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

type ReadFileTool struct {
	workDir string
}

func NewReadFileTool(workDir string) *ReadFileTool {
	return &ReadFileTool{workDir: workDir}
}

func (t *ReadFileTool) Name() string {
	return "read_file"
}

// Spec 声明该工具只读，默认策略放行。
func (t *ReadFileTool) Spec() ToolSpec { return ToolSpec{} }

// Meta 声明元属性：只读、幂等、10s 超时（见 docs/task-decomposition.md）。
func (t *ReadFileTool) Meta() schema.ToolMeta {
	return schema.ToolMeta{
		SideEffect: schema.SideEffectRead,
		Timeout:    10 * time.Second,
		Idempotent: true,
	}
}

func (t *ReadFileTool) Definition() schema.ToolDefinition {
	return schema.ToolDefinition{
		Name:        t.Name(),
		Description: "读取指定路径的文件内容（可指定行号区间）。请提供相对工作区的路径。",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"path": map[string]interface{}{
					"type":        "string",
					"description": "要读取的文件路径，如 cmd/claw/main.go",
				},
				"start_line": map[string]interface{}{
					"type":        "integer",
					"description": "起始行号（从 1 开始，含）。大文件先 grep 定位再读区间，避免整读。",
				},
				"end_line": map[string]interface{}{
					"type":        "integer",
					"description": "结束行号（从 1 开始，含）。省略表示读到文件末尾。",
				},
			},
			"required": []string{"path"},
		},
	}
}

type readFileArgs struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

func (t *ReadFileTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	var input readFileArgs
	if err := json.Unmarshal(args, &input); err != nil {
		return "", errkind.Wrap(errkind.InvalidArgs, fmt.Errorf("参数解析失败: %w", err))
	}

	fullPath, err := ResolveInWorkDir(t.workDir, input.Path)
	if err != nil {
		return "", err
	}

	file, err := os.Open(fullPath)
	if err != nil {
		return "", errkind.Wrap(errkind.KindFS(err), fmt.Errorf("打开文件失败: %w", err))
	}
	defer file.Close()

	content, err := io.ReadAll(file)
	if err != nil {
		return "", errkind.Wrap(errkind.Internal, fmt.Errorf("读取文件内容失败: %w", err))
	}

	// 长度上限由 registry 统一处理：超限部分落盘，只回预览与路径。
	return string(sliceLines(string(content), input.StartLine, input.EndLine)), nil
}

// sliceLines 取 1-based 行号区间 [start, end]；start 或 end 为 0 表示整段/到末尾。
// 末尾的 \n 不产生额外一行：文件 "a\nb\n" 是两行，不是三行。
func sliceLines(content string, start, end int) string {
	if start <= 0 {
		return content
	}
	lines := strings.Split(content, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if start > len(lines) {
		return ""
	}
	if end <= 0 || end > len(lines) {
		end = len(lines)
	}
	return strings.Join(lines[start-1:end], "\n")
}
