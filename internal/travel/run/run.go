// Package run adapts a finished Harness run to the travel domains. It does not
// run a model loop or interpret the business meaning of an answer.
package run

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/harness"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/provider"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// Keep the complete JSON well below the Registry's inline limit. Enforce this
// again on replay so a preview or partial JSON cannot be treated as evidence.
const MaxReceiptBytes = 4_000

var ErrUnverified = errors.New("未取得已验证且已提交的本次运行结果")

type Receipt struct {
	Name      string
	Arguments json.RawMessage
	Output    string
}

type Result struct {
	Candidate string
	Receipts  []Receipt
}

func ReadOnlyPolicy(names ...string) policy.Func {
	allowed := make(map[string]bool, len(names))
	for _, name := range names {
		allowed[name] = true
	}
	return func(ctx context.Context, call policy.Call) policy.Verdict {
		if ctx.Err() == nil && call.Known && !call.SideEffect && allowed[call.Tool] {
			return policy.Verdict{Decision: policy.Allow}
		}
		return policy.Verdict{Decision: policy.Deny, Reason: "不在本业务只读工具白名单内"}
	}
}

func Execute(ctx context.Context, b business.Business, p provider.LLMProvider, model, prompt string, requiredKeys ...string) (out Result, err error) {
	dir, err := os.MkdirTemp("", "travel-demo-")
	if err != nil {
		return out, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()

	sessionID := "demo-" + rand.Text()
	runID := "demo-run-" + rand.Text()
	res, runErr := harness.Run(ctx, b, harness.Options{
		WorkDir: dir, SessionID: sessionID, RunID: runID,
		Model: model, Provider: p, Prompt: prompt,
		MaxTurns: 6, MaxTokens: 8192, MaxDuration: 20 * time.Second,
		Verification: &harness.VerificationPlan{
			Kind: "json", RequiredKeys: requiredKeys, MaxRepairs: 1, Timeout: time.Second,
		},
	})
	if res != nil && res.Session != nil {
		defer func() { err = errors.Join(err, res.Session.Close()) }()
	}
	if runErr != nil {
		return out, fmt.Errorf("运行失败: %w", runErr)
	}
	if res == nil || res.Session == nil || res.Resumed || res.Run == nil || res.Run.ID != runID ||
		res.Run.Status != "completed" || res.Run.Verification != session.Passed {
		return out, ErrUnverified
	}
	events, err := res.Session.Events(ctx)
	if err != nil {
		return out, err
	}
	return VerifyInterval(events, 0, runID)
}

// VerifyInterval extracts the final JSON action and successful inline receipts
// from exactly one committed run. The caller must establish storage ownership
// and the end boundary; before is the exclusive starting sequence.
func VerifyInterval(events []session.Event, before int64, runID string) (Result, error) {
	if before < 0 || len(events) == 0 || runID == "" {
		return Result{}, ErrUnverified
	}
	started := false
	for i, ev := range events {
		if ev.Seq <= before || ev.Seq-before != int64(i)+1 {
			return Result{}, ErrUnverified
		}
		switch ev.Type {
		case session.TypeSessionStart:
			if before != 0 || i != 0 {
				return Result{}, ErrUnverified
			}
		case session.TypeTurnStart:
			var start session.TurnStart
			if ev.Decode(&start) != nil || (!started && (!start.RunStart || start.RunID != runID)) ||
				(started && (start.RunStart || start.RunID != "" && start.RunID != runID)) {
				return Result{}, ErrUnverified
			}
			started = true
		case session.TypeSessionEnd:
			if i != len(events)-1 {
				return Result{}, ErrUnverified
			}
		}
	}
	if !started {
		return Result{}, ErrUnverified
	}
	if before == 0 {
		return committedResult(events, runID)
	}
	// The kernel reducer takes a contiguous prefix starting at 1. Rebase a
	// private copy and all references it validates, never stitching in old data.
	rebased := make([]session.Event, len(events))
	local := func(seq *int64) bool {
		if *seq == 0 { // Optional reference is absent.
			return true
		}
		if *seq <= before || *seq-before > int64(len(events)) {
			return false
		}
		*seq -= before
		return true
	}
	for i, ev := range events {
		ev.Seq -= before
		if ev.Type == session.TypeTurnEnd {
			var end session.TurnEnd
			if ev.Decode(&end) != nil {
				return Result{}, ErrUnverified
			}
			if v := end.Verification; v != nil && (!local(&v.ActionSeq) || !local(&v.SourceSeq)) {
				return Result{}, ErrUnverified
			}
			if c := end.Checkpoint; c != nil {
				for _, fact := range c.Facts {
					for j := range fact.Evidence {
						if !local(&fact.Evidence[j].EventSeq) {
							return Result{}, ErrUnverified
						}
					}
				}
			}
			var err error
			ev.Data, err = json.Marshal(end)
			if err != nil {
				return Result{}, ErrUnverified
			}
		}
		rebased[i] = ev
	}
	return committedResult(rebased, runID)
}

func committedResult(events []session.Event, runID string) (Result, error) {
	state, err := session.DeriveTaskState(events)
	if err != nil {
		return Result{}, err
	}
	if !state.Started || !state.Ended || state.RunID != runID || state.Verification == nil ||
		state.Verification.Status != session.Passed || state.Verification.Kind != "json" || state.Reason != session.ReasonModelStopped {
		return Result{}, ErrUnverified
	}
	last := events[len(events)-1]
	var end session.SessionEnd
	if last.Type != session.TypeSessionEnd || last.Decode(&end) != nil || end.Run == nil ||
		end.Run.ID != runID || end.Run.Status != "completed" || end.Run.Verification != session.Passed {
		return Result{}, ErrUnverified
	}
	bySeq := make(map[int64]session.Event, len(events))
	for _, event := range events {
		bySeq[event.Seq] = event
	}
	action := bySeq[state.Verification.ActionSeq]
	var answer session.AssistantMessage
	if action.Type != session.TypeAssistantMessage || action.Decode(&answer) != nil || answer.Phase != session.PhaseAction || len(answer.ToolCalls) != 0 {
		return Result{}, ErrUnverified
	}
	out := Result{Candidate: answer.Content}
	for _, op := range state.Operations {
		if op.Status != "success" || op.ResultSeq >= action.Seq || op.ResultSeq <= op.RequestSeq || op.ArtifactRef != "" {
			continue
		}
		var req session.AssistantMessage
		var receipt session.ToolResult
		if bySeq[op.RequestSeq].Decode(&req) != nil || bySeq[op.ResultSeq].Decode(&receipt) != nil || op.Index < 0 || op.Index >= len(req.ToolCalls) {
			return Result{}, ErrUnverified
		}
		call := req.ToolCalls[op.Index]
		if req.Phase != session.PhaseAction || call.ID != receipt.CallID || op.Name != call.Name || op.Name != receipt.Name {
			return Result{}, ErrUnverified
		}
		if !receipt.IsError && receipt.ErrorKind == "" && len(receipt.Output) <= MaxReceiptBytes && json.Valid([]byte(receipt.Output)) {
			out.Receipts = append(out.Receipts, Receipt{op.Name, call.Arguments, receipt.Output})
		}
	}
	return out, nil
}

// DecodeObject accepts exactly one JSON object with known fields.
func DecodeObject(data string, dst any) error {
	if !strings.HasPrefix(strings.TrimSpace(data), "{") {
		return errors.New("必须提供 JSON 对象")
	}
	d := json.NewDecoder(strings.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return errors.New("只允许一个 JSON 对象")
	}
	return nil
}
