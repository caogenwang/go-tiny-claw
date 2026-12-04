package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

type EditFileTool struct {
	workDir string
}

func NewEditFileTool(workDir string) *EditFileTool {
	return &EditFileTool{workDir: workDir}
}

func (t *EditFileTool) Name() string {
	return "edit_file"
}

// Spec 声明副作用：该工具会改变工作区，默认被内核拒绝。
func (t *EditFileTool) Spec() ToolSpec { return ToolSpec{SideEffect: true} }

// Meta 声明元属性：写入文件、非幂等、20s 超时（含四级模糊匹配耗时）。
func (t *EditFileTool) Meta() schema.ToolMeta {
	return schema.ToolMeta{
		SideEffect: schema.SideEffectWrite,
		Timeout:    20 * time.Second,
		Idempotent: false,
	}
}

func (t *EditFileTool) Definition() schema.ToolDefinition {
	return schema.ToolDefinition{
		Name:        t.Name(),
		Description: "对现有文件进行局部的字符串替换。这比重写整个文件更安全、更快速。请提供足够的 old_text 上下文以确保匹配的唯一性。若指定 expected_sha256，会在替换前校验文件内容，防止并发修改冲突。",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"path": map[string]interface{}{
					"type":        "string",
					"description": "要修改的文件路径",
				},
				"old_text": map[string]interface{}{
					"type":        "string",
					"description": "文件中原有的文本。必须包含足够的上下文，以确保在文件中的唯一性。",
				},
				"new_text": map[string]interface{}{
					"type":        "string",
					"description": "要替换成的新文本",
				},
				"expected_sha256": map[string]interface{}{
					"type":        "string",
					"description": "（可选）期望的文件 SHA-256 哈希值（十六进制）。若指定，会在替换前校验文件内容是否匹配，不匹配时返回 conflict 错误并附当前哈希值。用于防止并发修改冲突。",
				},
			},
			"required": []string{"path", "old_text", "new_text"},
		},
	}
}

type editFileArgs struct {
	Path           string `json:"path"`
	OldText        string `json:"old_text"`
	NewText        string `json:"new_text"`
	ExpectedSHA256 string `json:"expected_sha256"` // 可选：并发冲突检测
}

func (t *EditFileTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	var input editFileArgs
	if err := json.Unmarshal(args, &input); err != nil {
		return "", errkind.Wrap(errkind.InvalidArgs, fmt.Errorf("参数解析失败: %w", err))
	}

	fullPath, err := ResolveInWorkDir(t.workDir, input.Path)
	if err != nil {
		return "", err
	}

	contentBytes, err := os.ReadFile(fullPath)
	if err != nil {
		return "", errkind.Wrap(errkind.KindFS(err), fmt.Errorf("读取文件失败，请确认路径是否正确: %w", err))
	}
	originalContent := string(contentBytes)

	// SHA-256 校验：防止并发修改冲突
	if input.ExpectedSHA256 != "" {
		actualHash := sha256.Sum256(contentBytes)
		actualHex := hex.EncodeToString(actualHash[:])
		if actualHex != input.ExpectedSHA256 {
			return "", errkind.Errorf(errkind.Conflict,
				"文件内容已变化，拒绝修改以避免覆盖其他修改。期望 SHA-256: %s，实际: %s。请重新读取文件并计算新的哈希值",
				input.ExpectedSHA256, actualHex)
		}
	}

	newContent, err := fuzzyReplace(originalContent, input.OldText, input.NewText)
	if err != nil {
		return "", err
	}

	if err := os.WriteFile(fullPath, []byte(newContent), 0644); err != nil {
		return "", errkind.Wrap(errkind.KindFS(err), fmt.Errorf("写回文件失败: %w", err))
	}

	return fmt.Sprintf("✅ 成功修改文件: %s", input.Path), nil
}

func fuzzyReplace(originalContent, oldText, newText string) (string, error) {
	// L1: 精确匹配
	count := strings.Count(originalContent, oldText)
	if count == 1 {
		return strings.Replace(originalContent, oldText, newText, 1), nil
	}
	if count > 1 {
		return "", errkind.Errorf(errkind.InvalidArgs, "old_text 匹配到了 %d 处，请提供更多的上下文代码以确保唯一性", count)
	}

	// L2: 换行符归一化
	normalizedContent := strings.ReplaceAll(originalContent, "\r\n", "\n")
	normalizedOld := strings.ReplaceAll(oldText, "\r\n", "\n")

	count = strings.Count(normalizedContent, normalizedOld)
	if count == 1 {
		return strings.Replace(normalizedContent, normalizedOld, newText, 1), nil
	}

	// L3: Trim Space 匹配
	trimmedOld := strings.TrimSpace(normalizedOld)
	if trimmedOld != "" {
		count = strings.Count(normalizedContent, trimmedOld)
		if count == 1 {
			return strings.Replace(normalizedContent, trimmedOld, newText, 1), nil
		}
	}

	// L4: 逐行去缩进匹配
	return lineByLineReplace(normalizedContent, normalizedOld, newText)
}

func lineByLineReplace(content, oldText, newText string) (string, error) {
	contentLines := strings.Split(content, "\n")
	oldLines := strings.Split(strings.TrimSpace(oldText), "\n")

	if len(oldLines) == 0 || len(contentLines) < len(oldLines) {
		return "", errkind.Errorf(errkind.InvalidArgs, "找不到该代码片段")
	}

	for i := range oldLines {
		oldLines[i] = strings.TrimSpace(oldLines[i])
	}

	matchCount := 0
	matchStartIndex := -1
	matchEndIndex := -1

	for i := 0; i <= len(contentLines)-len(oldLines); i++ {
		isMatch := true
		for j := 0; j < len(oldLines); j++ {
			if strings.TrimSpace(contentLines[i+j]) != oldLines[j] {
				isMatch = false
				break
			}
		}

		if isMatch {
			matchCount++
			matchStartIndex = i
			matchEndIndex = i + len(oldLines)
		}
	}

	if matchCount == 0 {
		return "", errkind.Errorf(errkind.InvalidArgs, "在文件中未找到 old_text，请检查内容和缩进")
	}
	if matchCount > 1 {
		return "", errkind.Errorf(errkind.InvalidArgs, "模糊匹配到了 %d 处代码，请提供更多上下文以定位", matchCount)
	}

	var newContentLines []string
	newContentLines = append(newContentLines, contentLines[:matchStartIndex]...)
	newContentLines = append(newContentLines, newText)
	newContentLines = append(newContentLines, contentLines[matchEndIndex:]...)

	return strings.Join(newContentLines, "\n"), nil
}
