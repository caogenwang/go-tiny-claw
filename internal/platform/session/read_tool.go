package session

import (
	"context"
	"encoding/json"
	"io"
	"os"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

const MaxReadBytes = 8 << 20

// ReadTool is the shared Web-only confined reader. The CLI tool supplies only
// definition/metadata; its Execute is never delegated to or exposed as a field.
// Host writers are outside this boundary; this is not an OS sandbox.
type ReadTool struct {
	definition *tools.ReadFileTool
	workDir    string
}

func NewReadTool(workDir string) *ReadTool {
	return &ReadTool{definition: tools.NewReadFileTool(workDir), workDir: workDir}
}
func (t *ReadTool) Name() string                      { return t.definition.Name() }
func (t *ReadTool) Definition() schema.ToolDefinition { return t.definition.Definition() }
func (t *ReadTool) Spec() tools.ToolSpec              { return t.definition.Spec() }
func (t *ReadTool) Meta() schema.ToolMeta             { return t.definition.Meta() }

func (t *ReadTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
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
		return "", errkind.Wrap(errkind.Denied, ErrUnsafePath)
	}
	defer root.Close()
	file, err := OpenRegularRead(root, args.Path)
	if err != nil {
		return "", errkind.Wrap(errkind.Denied, ErrUnsafePath)
	}
	defer file.Close()
	content, err := io.ReadAll(io.LimitReader(file, MaxReadBytes+1))
	if err != nil {
		return "", errkind.Wrap(errkind.Internal, io.ErrUnexpectedEOF)
	}
	if len(content) > MaxReadBytes {
		return "", errkind.Wrap(errkind.InvalidArgs, io.ErrShortBuffer)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return SliceReadLines(string(content), args.Start, args.End), nil
}

// SliceReadLines retains the existing Web line selection, without truncation.
// Registry spill remains the only output truncation layer.
func SliceReadLines(text string, start, end int) string {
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
