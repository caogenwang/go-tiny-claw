package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ctxpkg "github.com/yourname/go-tiny-claw/internal/context"
	"github.com/yourname/go-tiny-claw/internal/observability"
	"github.com/yourname/go-tiny-claw/internal/schema"
	"github.com/yourname/go-tiny-claw/internal/tools"
)

// scriptedProvider 前 toolTurns 轮各请求一次工具调用，之后返回纯文本结束任务。
type scriptedProvider struct {
	toolTurns int
	calls     int32
}

func (p *scriptedProvider) Generate(context.Context, []schema.Message, []schema.ToolDefinition) (*schema.Message, error) {
	n := atomic.AddInt32(&p.calls, 1)
	if int(n) <= p.toolTurns {
		return &schema.Message{
			Role: schema.RoleAssistant,
			ToolCalls: []schema.ToolCall{{
				ID:        fmt.Sprintf("call-%d", n),
				Name:      "noop",
				Arguments: json.RawMessage(`{}`),
			}},
		}, nil
	}
	return &schema.Message{Role: schema.RoleAssistant, Content: "任务完成"}, nil
}

// slowRegistry 每次执行固定耗时，使每个 Turn Span 的时长可被区分。
type slowRegistry struct {
	delay time.Duration
}

func (r *slowRegistry) Register(tools.BaseTool)                    {}
func (r *slowRegistry) Use(tools.MiddlewareFunc)                   {}
func (r *slowRegistry) GetAvailableTools() []schema.ToolDefinition { return nil }

func (r *slowRegistry) Execute(_ context.Context, call schema.ToolCall) schema.ToolResult {
	time.Sleep(r.delay)
	return schema.ToolResult{ToolCallID: call.ID, Output: "ok"}
}

func TestRunStopsAtMaxTurns(t *testing.T) {
	sess := ctxpkg.NewSession("test-max-turns", t.TempDir())
	eng := NewAgentEngine(&scriptedProvider{toolTurns: 100}, &slowRegistry{}, false, false, WithMaxTurns(3))

	err := eng.Run(context.Background(), sess, nil)
	if !errors.Is(err, ErrMaxTurnsExceeded) {
		t.Fatalf("期望 ErrMaxTurnsExceeded，实际: %v", err)
	}
}

func TestRunFinishesWhenModelStopsCallingTools(t *testing.T) {
	sess := ctxpkg.NewSession("test-clean-exit", t.TempDir())
	eng := NewAgentEngine(&scriptedProvider{toolTurns: 2}, &slowRegistry{}, false, false)

	if err := eng.Run(context.Background(), sess, nil); err != nil {
		t.Fatalf("期望正常结束，实际报错: %v", err)
	}
}

// 回归：defer turnSpan.EndSpan() 曾写在 for 循环里，
// 导致所有 Turn 的耗时都等于整个 Run 的耗时，Trace 无法用于归因。
func TestTurnSpansCoverOnlyTheirOwnTurn(t *testing.T) {
	sess := ctxpkg.NewSession("test-turn-spans", t.TempDir())
	const perTurn = 40 * time.Millisecond
	eng := NewAgentEngine(&scriptedProvider{toolTurns: 3}, &slowRegistry{delay: perTurn}, false, false)

	if err := eng.Run(context.Background(), sess, nil); err != nil {
		t.Fatalf("期望正常结束，实际报错: %v", err)
	}

	root := loadTrace(t, sess.WorkDir)
	if root.DurationMs < int64(3*perTurn/time.Millisecond) {
		t.Fatalf("根 Span 时长 %dms 不足三轮工具耗时", root.DurationMs)
	}

	turns := make(map[string]*observability.Span)
	for _, child := range root.Children {
		if strings.HasPrefix(child.Name, "Turn-") {
			turns[child.Name] = child
		}
	}
	// 三轮工具调用 + 一轮纯文本收尾
	if len(turns) != 4 {
		t.Fatalf("期望 4 个 Turn Span，实际 %d 个", len(turns))
	}

	for i := 1; i <= 3; i++ {
		name := fmt.Sprintf("Turn-%d", i)
		span, ok := turns[name]
		if !ok {
			t.Fatalf("缺少 %s", name)
		}
		if span.DurationMs < int64(perTurn/time.Millisecond) {
			t.Fatalf("%s 时长 %dms 短于其工具耗时，Span 边界有误", name, span.DurationMs)
		}
		if span.DurationMs*2 > root.DurationMs {
			t.Fatalf("%s 时长 %dms 接近根 Span 的 %dms，说明 Turn Span 覆盖了整个 Run",
				name, span.DurationMs, root.DurationMs)
		}
	}
}

func loadTrace(t *testing.T, workDir string) *observability.Span {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(workDir, ".claw", "traces", "trace_*.json"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("期望恰好一个 trace 文件，实际 %v (err=%v)", matches, err)
	}
	raw, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatalf("读取 trace 失败: %v", err)
	}
	var span observability.Span
	if err := json.Unmarshal(raw, &span); err != nil {
		t.Fatalf("解析 trace 失败: %v", err)
	}
	return &span
}
