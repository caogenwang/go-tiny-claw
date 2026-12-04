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
		Description: "创建或覆盖写入一个文件。如果目录不存在会自动创建。请提供相对于工作区的相对路径。",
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
			},
			"required": []string{"path", "content"},
		},
	}
}

type writeFileArgs struct {
	Path    string `json:"path"`
	Content string `json:"content"`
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

	if err := os.MkdirAll(filepath.Dir(fullPath), 0755); err != nil {
		return "", errkind.Wrap(errkind.KindFS(err), fmt.Errorf("创建父目录失败: %w", err))
	}

	err = os.WriteFile(fullPath, []byte(input.Content), 0644)
	if err != nil {
		return "", errkind.Wrap(errkind.KindFS(err), fmt.Errorf("写入文件失败: %w", err))
	}

	return fmt.Sprintf("成功将内容写入到文件: %s", input.Path), nil
}
