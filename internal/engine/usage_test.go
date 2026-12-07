package engine

import (
	"context"
	"math"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

func TestMergeUsageRejectsNegativeAndOverflow(t *testing.T) {
	cases := [][2]*schema.Usage{
		{{PromptTokens: -1}, nil},
		{nil, {CompletionTokens: -1}},
		{{PromptTokens: math.MaxInt}, {PromptTokens: 1}},
		{{CompletionTokens: math.MaxInt}, {CompletionTokens: 1}},
		{{PromptTokens: math.MaxInt}, {CompletionTokens: 1}},
		{{PromptTokens: math.MinInt}, {PromptTokens: math.MinInt}},
	}
	for _, c := range cases {
		if _, err := mergeUsage(c[0], c[1]); err == nil {
			t.Fatal("invalid merge accepted", c)
		}
	}
	got, err := mergeUsage(&schema.Usage{PromptTokens: 3, CompletionTokens: 4}, &schema.Usage{PromptTokens: 5, CompletionTokens: 6})
	if err != nil || got.PromptTokens != 8 || got.CompletionTokens != 10 {
		t.Fatal(got, err)
	}
	if got, err := mergeUsage(nil, nil); got != nil || err != nil {
		t.Fatal(got, err)
	}
}

type invalidThinkingUsageProvider struct{ calls int }

func (p *invalidThinkingUsageProvider) Generate(context.Context, []schema.Message, []schema.ToolDefinition) (*schema.Message, error) {
	p.calls++
	return &schema.Message{Content: "thought", Usage: &schema.Usage{PromptTokens: -1}}, nil
}
func TestInvalidThinkingUsageStopsBeforeActionRequest(t *testing.T) {
	sess := newTestSession(t, "invalid-thinking-usage")
	p := &invalidThinkingUsageProvider{}
	eng := NewAgentEngine(p, &slowRegistry{}, true)
	if err := eng.Run(context.Background(), sess, "task", nil); err == nil {
		t.Fatal("invalid thinking usage accepted")
	}
	if p.calls != 1 {
		t.Fatal("action was called after invalid thinking usage", p.calls)
	}
}
