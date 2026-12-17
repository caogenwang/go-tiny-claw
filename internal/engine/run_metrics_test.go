package engine

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/caogenwang/go-tiny-claw/internal/observability"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"strings"
	"testing"
	"time"
)

type measuredFixture struct {
	n       int
	failure error
}

func (p *measuredFixture) Generate(ctx context.Context, _ []schema.Message, _ []schema.ToolDefinition) (*schema.Message, error) {
	p.n++
	if p.failure != nil {
		return nil, p.failure
	}
	if p.n == 1 {
		return &schema.Message{Role: schema.RoleAssistant, Usage: &schema.Usage{PromptTokens: 2}}, nil
	}
	return &schema.Message{Role: schema.RoleAssistant, Content: "private-answer", Usage: &schema.Usage{CompletionTokens: 3}}, nil
}
func TestRunMeasurementsAcrossResume(t *testing.T) {
	s := newTestSession(t, "runs")
	p := &measuredFixture{}
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := NewAgentEngine(p, &slowRegistry{}, i == 0).Run(ctx, s, "private-task", nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := NewAgentEngine(p, &slowRegistry{}, false, WithMaxTokens(1)).Run(ctx, s, "blocked", nil); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatal(err)
	}
	ev, err := s.Events(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rs := observability.DeriveRuns(ev)
	b, _ := json.Marshal(rs)
	if len(rs) != 3 || rs[0].ID == rs[1].ID || rs[0].ID == "" || len(rs[0].Models) != 2 || len(rs[1].Models) != 1 || len(rs[2].Models) != 0 || rs[2].Reason != "token_budget" || rs[0].Availability != "provider" || rs[1].Availability != "provider" || *rs[0].Input != 2 || *rs[0].Output != 3 || *rs[1].Input != 0 || *rs[1].Output != 3 || strings.Contains(string(b), "private-") {
		t.Fatal(string(b))
	}
	if u, err := s.Usage(); err != nil || u.PromptTokens != 2 || u.CompletionTokens != 6 {
		t.Fatal(u, err)
	}
	if _, err = session.DeriveMessages(ev, session.DeriveOptions{}); err != nil {
		t.Fatal(err)
	}
}
func TestMeasuredEnd(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{{schema.ErrRefusal, "refusal"}, {schema.ErrOutputLimit, "output_limit"}, {context.Canceled, "canceled"}, {context.DeadlineExceeded, "timeout"}, {errors.New("private-token"), "model_error"}} {
		t.Run(tc.want, func(t *testing.T) {
			s := newTestSession(t, tc.want)
			ctx := context.Background()
			err := NewAgentEngine(&measuredFixture{failure: tc.err}, &slowRegistry{}, false).Run(ctx, s, "private-task", nil)
			if !errors.Is(err, tc.err) {
				t.Fatal(err)
			}
			ev, _ := s.Events(ctx)
			rs := observability.DeriveRuns(ev)
			b, _ := json.Marshal(rs)
			if len(rs) != 1 || rs[0].Reason != tc.want || len(rs[0].Models) != 1 || rs[0].Availability != "unavailable" || strings.Contains(string(b), "private-") {
				t.Fatal(string(b))
			}
		})
	}
}
func TestMeasuredToolTurns(t *testing.T) {
	s := newTestSession(t, "tools")
	ctx := context.Background()
	err := NewAgentEngine(&scriptedProvider{toolTurns: 2}, &slowRegistry{delay: time.Millisecond}, false).Run(ctx, s, "task", nil)
	if err != nil {
		t.Fatal(err)
	}
	ev, _ := s.Events(ctx)
	rs := observability.DeriveRuns(ev)
	if len(rs) != 1 || len(rs[0].Tools) != 2 || len(rs[0].Models) != 3 || rs[0].Availability != "unavailable" || rs[0].Status != "completed" || rs[0].Tools[0].Ref == rs[0].Tools[1].Ref {
		t.Fatalf("%+v", rs)
	}
}
