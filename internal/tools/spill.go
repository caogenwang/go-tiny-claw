package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxInlineBytes 是回给模型的一次工具输出上限。超过它的内容不丢弃：
// 全文写入工作区的溢写目录，模型拿到的是预览、路径与分页命令。
const maxInlineBytes = 8000

// outputRelDir 是溢写目录，相对工作区。它属于工作区产物，不属于某次会话。
const outputRelDir = ".claw/outputs"

// inlineOutput 把工具输出压到模型可承受的长度。
//
// 超限时返回「预览 + 全文相对路径 + 分页命令」；落盘失败时把失败原因写进同一段文本。
// 后者不能吞掉：吞掉就等于静默丢内容，模型会以为看到的预览就是全部。
func inlineOutput(workDir, tool, output string) string {
	if len(output) <= maxInlineBytes {
		return output
	}

	preview := truncateAtBoundary(output, maxInlineBytes)
	rel, err := writeOutput(workDir, tool, output)
	if err != nil {
		return fmt.Sprintf("%s\n\n...[输出共 %d 字节，已截断；全文落盘失败：%v]...", preview, len(output), err)
	}
	return fmt.Sprintf("%s\n\n...[输出共 %d 字节，以上为前 %d 字节。全文见 %s，可用 `sed -n '1,200p' %s` 分段查看]...",
		preview, len(output), len(preview), rel, rel)
}

// inlineWithSink keeps the common preview bound while delegating storage only.
// A reference is opaque: retrieval instructions belong to the trusted resource
// adapter, not a generic assumption that every sink is a workspace file.
func inlineWithSink(ctx context.Context, sink OutputSink, tool, output string) (string, string, error) {
	if len(output) <= maxInlineBytes {
		return output, "", nil
	}
	preview := truncateAtBoundary(output, maxInlineBytes)
	failure := fmt.Sprintf("%s\n\n...[输出共 %d 字节，以上仅为预览；全文产物保存未确认]...", preview, len(output))
	if err := ctx.Err(); err != nil {
		return failure, "", err
	}
	ref, err := sink(ctx, tool, output)
	if err == nil {
		err = ctx.Err() // A late success after cancellation is not a storage ACK.
	}
	if err != nil {
		return failure, "", err // Do not expose paths, credentials, or the raw error.
	}
	if len(ref) == 0 || len(ref) > 512 || !utf8.ValidString(ref) || strings.IndexFunc(ref, unicode.IsControl) >= 0 {
		return failure, "", errors.New("invalid output resource reference")
	}
	return fmt.Sprintf("%s\n\n...[输出共 %d 字节，以上为前 %d 字节；全文产物引用：%s]...", preview, len(output), len(preview), ref), ref, nil
}

// truncateAtBoundary 在 max 字节内截断，且不切开一个 UTF-8 字符。
// 附近有换行时退到换行处：半行没有信息量，还容易被读成文件到此为止。
func truncateAtBoundary(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	if idx := strings.LastIndexByte(s[:cut], '\n'); idx > cut*4/5 {
		cut = idx
	}
	return s[:cut]
}

// writeOutput 把全文写入溢写目录，返回相对工作区的路径，供模型用 read_file 或 bash 取回。
// 文件名由 CreateTemp 分配：同一轮的多个工具并发落盘，按时间戳命名会撞名。
func writeOutput(workDir, tool, output string) (string, error) {
	dir := filepath.Join(workDir, filepath.FromSlash(outputRelDir))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	file, err := os.CreateTemp(dir, tool+"-*.txt")
	if err != nil {
		return "", err
	}
	if _, err := file.WriteString(output); err != nil {
		// 清理失败也无妨：这个路径从不返回给模型。
		file.Close()
		os.Remove(file.Name())
		return "", err
	}
	if err := file.Close(); err != nil {
		// 关闭失败时的清理同样只做尽力而为。
		os.Remove(file.Name())
		return "", err
	}
	return outputRelDir + "/" + filepath.Base(file.Name()), nil
}
