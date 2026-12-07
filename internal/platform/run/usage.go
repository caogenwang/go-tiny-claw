// Package run holds platform run projections, never model message construction.
package run

import (
	"errors"
	"math"

	"github.com/caogenwang/go-tiny-claw/internal/session"
)

const maxPublicTokens int64 = 9007199254740991

// RecordedUsage is not an upstream bill. Explicit zero usage is partial, while
// no recorded usage is unknown with null counts.
type RecordedUsage struct {
	PromptTokens     *int64 `json:"prompt_tokens"`
	CompletionTokens *int64 `json:"completion_tokens"`
	Completeness     string `json:"completeness"`
}

type UsageAccumulator struct {
	prompt     int64
	completion int64
	known      bool
	err        error
}

func (a *UsageAccumulator) Add(ev session.Event) error {
	if a.err != nil {
		return a.err
	}
	if ev.Type != session.TypeAssistantMessage {
		return nil
	}
	var message session.AssistantMessage
	if err := ev.Decode(&message); err != nil {
		a.err = err
		return err
	}
	if message.Usage == nil {
		return nil
	}
	p, c := int64(message.Usage.PromptTokens), int64(message.Usage.CompletionTokens)
	if p < 0 || c < 0 || p > math.MaxInt64-a.prompt || c > math.MaxInt64-a.completion {
		a.err = errors.New("invalid recorded token usage")
		return a.err
	}
	prompt, completion := a.prompt+p, a.completion+c
	if prompt > maxPublicTokens || completion > maxPublicTokens || completion > math.MaxInt64-prompt {
		a.err = errors.New("recorded token usage cannot be safely projected")
		return a.err
	}
	a.prompt, a.completion, a.known = prompt, completion, true
	return nil
}

func (a *UsageAccumulator) Snapshot() (RecordedUsage, error) {
	if a.err != nil {
		return RecordedUsage{}, a.err
	}
	if !a.known {
		return RecordedUsage{Completeness: "unknown"}, nil
	}
	p, c := a.prompt, a.completion
	return RecordedUsage{PromptTokens: &p, CompletionTokens: &c, Completeness: "partial"}, nil
}
