package main

import (
	"context"
	"encoding/json"
	"io"
	"os"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

const maxWebReadBytes = 8 << 20

// Only Web uses this wrapper. CLI file tools and policies remain unchanged.
// The embedded tool supplies the existing definition and metadata, not Execute.
type workspaceReadTool struct {
	*tools.ReadFileTool
	workDir string
}

func newWorkspaceReadTool(workDir string) *workspaceReadTool {
	return &workspaceReadTool{ReadFileTool: tools.NewReadFileTool(workDir), workDir: workDir}
}

func (t *workspaceReadTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Path  string `json:"path"`
		Start int    `json:"start_line"`
		End   int    `json:"end_line"`
	}
	if err := json.Unmarshal(raw, &args); err != nil || args.Start < 0 || args.End < 0 || args.End > 0 && args.Start > args.End {
		return "", errkind.Wrap(errkind.InvalidArgs, io.ErrUnexpectedEOF)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	root, err := os.OpenRoot(t.workDir)
	if err != nil {
		return "", errkind.Wrap(errkind.Denied, workspace.ErrUnsafePath)
	}
	defer root.Close()
	file, err := workspace.OpenRegularRead(root, args.Path)
	if err != nil {
		return "", errkind.Wrap(errkind.Denied, workspace.ErrUnsafePath)
	}
	defer file.Close()
	// Bounded read even when the host grows a file while it is being read. Registry
	// spill handling is still the only output truncation layer.
	content, err := io.ReadAll(io.LimitReader(file, maxWebReadBytes+1))
	if err != nil {
		return "", errkind.Wrap(errkind.Internal, io.ErrUnexpectedEOF)
	}
	if len(content) > maxWebReadBytes {
		return "", errkind.Wrap(errkind.InvalidArgs, io.ErrShortBuffer)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return webSliceLines(string(content), args.Start, args.End), nil
}

func webSliceLines(text string, start, end int) string {
	if start <= 0 && end <= 0 {
		return text
	}
	if start <= 0 {
		start = 1
	}
	line, begin, stop := 1, -1, len(text)
	for i := 0; i < len(text); i++ {
		if line == start && begin < 0 {
			begin = i
		}
		if text[i] == '\n' {
			if end > 0 && line == end {
				stop = i
				break
			}
			line++
		}
	}
	if begin < 0 {
		return ""
	}
	if stop > begin && text[stop-1] == '\n' {
		stop--
	}
	return text[begin:stop]
}
