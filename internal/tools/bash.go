package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

// DefaultBashTimeout 是单条命令的默认超时。
const DefaultBashTimeout = 30 * time.Second

type BashTool struct {
	workDir string
	timeout time.Duration
}

func NewBashTool(workDir string) *BashTool {
	return &BashTool{workDir: workDir, timeout: DefaultBashTimeout}
}

func (t *BashTool) Name() string {
	return "bash"
}

// Spec 声明副作用：该工具会改变工作区，默认被内核拒绝。
func (t *BashTool) Spec() ToolSpec { return ToolSpec{SideEffect: true} }

// Meta 声明元属性：执行命令、非幂等、默认 30s 超时。
func (t *BashTool) Meta() schema.ToolMeta {
	return schema.ToolMeta{
		SideEffect: schema.SideEffectExec,
		Timeout:    t.timeout,
		Idempotent: false,
	}
}

func (t *BashTool) Definition() schema.ToolDefinition {
	return schema.ToolDefinition{
		Name:        t.Name(),
		Description: "在当前工作区执行任意的 bash 命令。支持链式命令(如 &&)。返回标准输出(stdout)和标准错误(stderr)。",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"command": map[string]interface{}{
					"type":        "string",
					"description": "要执行的 bash 命令",
				},
			},
			"required": []string{"command"},
		},
	}
}

type bashArgs struct {
	Command string `json:"command"`
}

// Execute 执行一条 bash 命令。
//
// 非零退出码、超时、无法启动都作为 error 返回，registry 据此把工具结果标记为失败。
// 返回 error 时仍返回已捕获的输出：排查失败原因靠的就是 stderr。
func (t *BashTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	var input bashArgs
	if err := json.Unmarshal(args, &input); err != nil {
		return "", errkind.Wrap(errkind.InvalidArgs, fmt.Errorf("参数解析失败: %w", err))
	}
	if strings.TrimSpace(input.Command) == "" {
		return "", errkind.Errorf(errkind.InvalidArgs, "command 不能为空")
	}

	timeoutCtx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()

	cmd := exec.CommandContext(timeoutCtx, "bash", "-c", input.Command)
	cmd.Dir = t.workDir

	out, runErr := cmd.CombinedOutput()
	output := string(out)

	// 超时要先于 runErr 判定：CommandContext 杀掉进程时 runErr 只说 "signal: killed"。
	if errors.Is(timeoutCtx.Err(), context.DeadlineExceeded) {
		return output, errkind.Errorf(errkind.Timeout, "命令执行超时(%s)，已被系统强制终止", t.timeout)
	}

	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			return output, errkind.Errorf(errkind.ExitCode, "命令以退出码 %d 失败", exitErr.ExitCode())
		}
		return output, errkind.Wrap(errkind.Internal, fmt.Errorf("无法启动命令: %w", runErr))
	}

	if strings.TrimSpace(output) == "" {
		return "命令执行成功，无终端输出。", nil
	}
	return output, nil
}
