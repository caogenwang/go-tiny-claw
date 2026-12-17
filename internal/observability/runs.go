package observability

import (
	"math"

	"github.com/caogenwang/go-tiny-claw/internal/session"
)

type RunMetrics struct {
	session.RunOutcome
	session.Calls
	Turns        int      `json:"turns"`
	ModelCount   int      `json:"model_count"`
	ToolCount    int      `json:"tool_count"`
	Denied       int      `json:"tool_denied"`
	ToolErrors   int      `json:"tool_errors"`
	ToolSkipped  int      `json:"tool_not_executed"`
	Availability string   `json:"usage_status"`
	Input        *int     `json:"input_tokens,omitempty"`
	Output       *int     `json:"output_tokens,omitempty"`
	Cost         *float64 `json:"estimated_cny,omitempty"`
}

// DeriveRuns returns only committed runs with measured evidence. An incomplete
// prefix or an old log must not be attributed to the next run.
func DeriveRuns(events []session.Event) []RunMetrics {
	var out []RunMetrics
	var r RunMetrics
	for _, ev := range events {
		switch ev.Type {
		case session.TypeTurnStart:
			var d session.TurnStart
			if ev.Decode(&d) != nil {
				continue
			}
			if d.RunStart {
				r = RunMetrics{}
				r.ID = d.RunID
			}
			r.Turns++
		case session.TypeAssistantMessage:
			var d session.AssistantMessage
			if ev.Decode(&d) == nil {
				r.Models = append(r.Models, d.Models...)
			}
		case session.TypeAssistantError:
			var d session.AssistantError
			if ev.Decode(&d) == nil {
				r.Models = append(r.Models, d.Models...)
			}
		case session.TypeContextCompacted:
			var d session.ContextCompacted
			if ev.Decode(&d) == nil && d.Model != nil {
				r.Models = append(r.Models, *d.Model)
			}
		case session.TypeToolResult:
			var d session.ToolResult
			if ev.Decode(&d) == nil && d.Observation != nil {
				r.Tools = append(r.Tools, *d.Observation)
			}
		case session.TypeSessionEnd:
			var d session.SessionEnd
			if ev.Decode(&d) == nil && d.Run != nil {
				if r.ID != d.Run.ID {
					r = RunMetrics{}
				}
				r.RunOutcome = *d.Run
				r.total()
				out = append(out, r)
			}
			r = RunMetrics{}
		}
	}
	return out
}

// Totals include child attempts once, but not their (overlapping) wall times.
func (r *RunMetrics) total() {
	cost, priced, partial := 0.0, true, false
	add := func(sum **int, n *int) {
		if n == nil || *n < 0 {
			partial = true
			return
		}
		if *sum == nil {
			*sum = new(int)
		}
		if *n > math.MaxInt-**sum {
			partial = true
			return
		}
		**sum += *n
	}
	hasCacheCounts := false
	var visit func(session.Calls)
	visit = func(c session.Calls) {
		for _, m := range c.Models {
			r.ModelCount++
			if m.CachedInput != nil || m.CacheWrite != nil {
				hasCacheCounts = true
			}
			if m.Tokens == nil {
				partial = true
				continue
			}
			in, out := m.Tokens.Input, m.Tokens.Output
			add(&r.Input, in)
			add(&r.Output, out)
			if _, ok := PricingModel[m.Model]; !ok || in == nil || out == nil || (m.CachedInput != nil && *m.CachedInput != 0) || (m.CacheWrite != nil && *m.CacheWrite != 0) {
				priced = false
			} else {
				cost += CostCNY(m.Model, *in, *out)
			}
		}
		for _, t := range c.Tools {
			r.ToolCount++
			switch t.Status {
			case "success":
			case "denied":
				r.Denied++
			case "not_executed":
				r.ToolSkipped++
			default:
				r.ToolErrors++
			}
			if t.Children != nil {
				visit(*t.Children)
			}
		}
	}
	visit(r.Calls)
	switch {
	case r.Input == nil && r.Output == nil && !hasCacheCounts:
		r.Availability = "unavailable"
	case partial:
		r.Availability = "partial"
	default:
		r.Availability = "provider"
		if priced {
			r.Cost = &cost
		}
	}
}
