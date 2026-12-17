package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/provider"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

var labelPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,127}$`)

func label(v string) string {
	if !labelPattern.MatchString(v) {
		return "unknown"
	}
	return v
}

func WithRunIdentity(id, model string) EngineOption {
	return func(e *AgentEngine) { e.runID = id; e.model = label(model) }
}

func (e *AgentEngine) identity() string {
	if labelPattern.MatchString(e.runID) {
		return e.runID
	}
	var id [16]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

func elapsed(start time.Time) session.Interval {
	end := time.Now()
	return session.Interval{Started: start.UTC(), Ended: end.UTC(), DurationMS: end.Sub(start).Milliseconds()}
}

var errDuration = errors.New("engine duration budget")

func outcome(ctx context.Context, err error) (string, string, string) {
	switch {
	case err == nil:
		return session.ReasonModelStopped, "completed", "normal"
	case errors.Is(err, ErrMaxTurnsExceeded):
		return session.ReasonMaxTurns, "limited", "max_turns"
	case errors.Is(err, ErrBudgetExceeded):
		if errors.Is(context.Cause(ctx), errDuration) {
			return session.ReasonBudget, "limited", "duration_budget"
		}
		return session.ReasonBudget, "limited", "token_budget"
	case errors.Is(err, schema.ErrCallBudget):
		return session.ReasonError, "limited", "call_budget"
	case errors.Is(err, schema.ErrOutputLimit):
		return session.ReasonError, "limited", "output_limit"
	case errors.Is(err, schema.ErrRefusal):
		return session.ReasonError, "failed", "refusal"
	case errors.Is(err, schema.ErrToolFailure):
		return session.ReasonError, "failed", "tool_failure"
	case errors.Is(err, context.DeadlineExceeded) || errkind.Of(err) == errkind.Timeout:
		return session.ReasonError, "failed", "timeout"
	case errors.Is(err, context.Canceled) || errkind.Of(err) == errkind.Canceled:
		return session.ReasonError, "canceled", "canceled"
	case errors.Is(err, ErrVerification):
		return session.ReasonError, "failed", "verification_failed"
	case errors.Is(err, errModel):
		return session.ReasonError, "failed", "model_error"
	default:
		return session.ReasonError, "failed", "harness_error"
	}
}

var errModel = errors.New("model failure")

type identityProvider interface{ MetricIdentity() (string, string) }

// measure takes a snapshot before the legacy thinking/action usage merge.
func (e *AgentEngine) measure(p provider.LLMProvider, turn int, phase string, stream bool, fn func() (*schema.Message, error)) (*schema.Message, session.ModelObservation, error) {
	m := session.ModelObservation{Turn: turn, Phase: phase, Stream: stream, Provider: "unknown", Model: label(e.model), Source: "unavailable", Stop: "unknown"}
	if phase == "summary" && e.summaryProvider != nil {
		m.Model = "unknown"
	}
	if meta, ok := p.(identityProvider); ok {
		n, id := meta.MetricIdentity()
		m.Provider = label(n)
		if id != "" {
			m.Model = label(id)
		}
	}
	start := time.Now()
	resp, err := fn()
	m.Interval = elapsed(start)
	if err == nil && resp == nil {
		err = errors.New("empty model response")
	}
	if resp != nil {
		switch resp.Stop {
		case "stop", "tool_calls", "refusal", "output_limit":
			m.Stop = resp.Stop
		}
		if err == nil {
			switch m.Stop {
			case "refusal":
				err = schema.ErrRefusal
			case "output_limit":
				err = schema.ErrOutputLimit
			}
		}
		if err == nil && phase == session.PhaseAction && strings.TrimSpace(resp.Content) == "" && len(resp.ToolCalls) == 0 {
			err = errors.New("模型未返回最终答复或工具调用")
		}
		if u, invalid := mergeUsage(nil, resp.Usage); invalid != nil {
			err = errors.Join(err, invalid)
		} else if resp.Observed != nil {
			m.Tokens = &schema.TokenCounts{Input: counter(resp.Observed.Input), Output: counter(resp.Observed.Output)}
		} else if u != nil {
			m.Tokens = &schema.TokenCounts{Input: &u.PromptTokens, Output: &u.CompletionTokens}
		}
		m.CachedInput, m.CacheWrite = counter(resp.CachedInput), counter(resp.CacheWrite)
		switch {
		case m.Tokens != nil && m.Tokens.Input != nil && m.Tokens.Output != nil:
			m.Source = "provider"
		case m.Tokens != nil && (m.Tokens.Input != nil || m.Tokens.Output != nil), m.CachedInput != nil, m.CacheWrite != nil:
			m.Source = "partial"
		default:
			m.Tokens = nil
		}
	}
	if err != nil {
		m.Error = errkind.Of(err)
		if !m.Error.Valid() {
			m.Error = errkind.Internal
		}
		_, _, m.Stop = outcome(context.Background(), errors.Join(errModel, err))
		if m.Stop == "timeout" {
			m.Error = errkind.Timeout
		}
		if m.Stop == "canceled" {
			m.Error = errkind.Canceled
		}
	}
	return resp, m, err
}

// Snapshot counters so a reused provider buffer cannot change pending evidence.
func counter(n *int) *int {
	if n == nil || *n < 0 {
		return nil
	}
	v := *n
	return &v
}

func (e *AgentEngine) compact(ctx context.Context, s *session.Session, opts session.DeriveOptions, turn int) ([]schema.Message, bool, error) {
	var m session.ModelObservation
	return s.CompactMeasured(ctx, opts, e.compactPolicy, func(ctx context.Context, msgs []schema.Message) (string, error) {
		return e.summarizeMeasured(ctx, msgs, turn, &m)
	}, e.tokenCounter, &m)
}

type childKey struct{}

func observeTool(start time.Time, turn int, ref string, registry tools.Registry, name string, res schema.ToolResult) session.ToolObservation {
	o := session.ToolObservation{Interval: elapsed(start), Turn: turn, Ref: ref, Name: "unknown", Status: "success", Error: res.ErrorKind}
	_, known := registry.Spec(name)
	if known {
		o.Name = label(name)
	}
	if !o.Error.Valid() {
		o.Error = ""
	}
	if res.IsError {
		if o.Error == "" {
			o.Error = errkind.Internal
		}
		o.Status = "failed"
		switch res.ErrorKind {
		case errkind.Canceled, errkind.Timeout, errkind.Denied:
			o.Status = string(res.ErrorKind)
		case errkind.InvalidArgs:
			// Only a failed lookup proves that no tool implementation was invoked.
			if !known {
				o.Status = "not_executed"
			}
		}
	}
	return o
}
