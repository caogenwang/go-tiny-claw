package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

type WriteFileTool struct {
	workDir string
}

func NewWriteFileTool(workDir string) *WriteFileTool {
	return &WriteFileTool{workDir: workDir}
}

func (t *WriteFileTool) Name() string {
	return "write_file"
}

// Spec 声明副作用：该工具会改变工作区，默认被内核拒绝。
func (t *WriteFileTool) Spec() ToolSpec { return ToolSpec{SideEffect: true} }

// Meta 声明元属性：写入文件、非幂等、15s 超时。
func (t *WriteFileTool) Meta() schema.ToolMeta {
	return schema.ToolMeta{
		SideEffect: schema.SideEffectWrite,
		Timeout:    15 * time.Second,
		Idempotent: false,
	}
}

func (t *WriteFileTool) Definition() schema.ToolDefinition {
	return schema.ToolDefinition{
		Name:        t.Name(),
		Description: "创建或写入一个文件。如果目录不存在会自动创建。请提供相对于工作区的相对路径。if_exists 控制文件已存在时的行为：\"overwrite\"（默认）直接覆盖；\"fail\" 时文件已存在会返回错误，强制先读取确认再决定是否覆盖。",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"path": map[string]interface{}{
					"type":        "string",
					"description": "要写入的文件路径，如 src/main.go",
				},
				"content": map[string]interface{}{
					"type":        "string",
					"description": "要写入的完整文件内容",
				},
				"if_exists": map[string]interface{}{
					"type":        "string",
					"enum":        []string{"overwrite", "fail"},
					"description": "文件已存在时的行为。overwrite（默认）：直接覆盖；fail：返回错误，不覆盖。",
				},
			},
			"required": []string{"path", "content"},
		},
	}
}

type writeFileArgs struct {
	Path     string `json:"path"`
	Content  string `json:"content"`
	IfExists string `json:"if_exists"` // "overwrite"（默认）或 "fail"
}

func (t *WriteFileTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	var input writeFileArgs
	if err := json.Unmarshal(args, &input); err != nil {
		return "", errkind.Wrap(errkind.InvalidArgs, fmt.Errorf("参数解析失败: %w", err))
	}

	fullPath, err := ResolveInWorkDir(t.workDir, input.Path)
	if err != nil {
		return "", err
	}

	// if_exists 校验：fail 模式下文件已存在时拒绝覆盖
	if input.IfExists == "fail" {
		if _, statErr := os.Stat(fullPath); statErr == nil {
			return "", errkind.Errorf(errkind.Conflict, "文件已存在: %s。若确认要覆盖，请将 if_exists 设为 \"overwrite\"，或先用 read_file 读取确认内容", input.Path)
		}
	}

	if err := os.MkdirAll(filepath.Dir(fullPath), 0755); err != nil {
		return "", errkind.Wrap(errkind.KindFS(err), fmt.Errorf("创建父目录失败: %w", err))
	}

	err = os.WriteFile(fullPath, []byte(input.Content), 0644)
	if err != nil {
		return "", errkind.Wrap(errkind.KindFS(err), fmt.Errorf("写入文件失败: %w", err))
	}

	return fmt.Sprintf("成功将内容写入到文件: %s", input.Path), nil
}
