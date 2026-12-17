package eval

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"strings"

	"github.com/caogenwang/go-tiny-claw/internal/observability"
)

type FixedReport struct {
	Suite       string        `json:"suite"`
	Source      string        `json:"source"`
	Environment string        `json:"environment"`
	Provider    string        `json:"provider"`
	Model       string        `json:"model"`
	MaxTurns    int           `json:"max_turns"`
	Summary     FixedSummary  `json:"summary"`
	Results     []FixedResult `json:"results"`
}

type Counts struct {
	Models     int      `json:"model_calls"`
	Tools      int      `json:"tool_requests"`
	Errors     int      `json:"tool_errors"`
	Denied     int      `json:"denied"`
	Skipped    int      `json:"not_executed"`
	Input      *int     `json:"input_tokens"`
	Output     *int     `json:"output_tokens"`
	Cached     *int     `json:"cached_input_tokens"`
	CacheWrite *int     `json:"cache_write_tokens"`
	Cost       *float64 `json:"estimated_cny"`
}

type FixedResult struct {
	ID           string   `json:"id"`
	Allow        []string `json:"allowed_tools"`
	Passed       bool     `json:"passed"`
	Failed       []string `json:"failed_criteria,omitempty"`
	Criteria     int      `json:"criteria"`
	Status       string   `json:"status"`
	Reason       string   `json:"reason"`
	Verification string   `json:"verification"`
	Checks       int      `json:"checks"`
	Code         string   `json:"verification_code,omitempty"`
	NeedsReview  bool     `json:"needs_review"`
	DurationUS   int64    `json:"duration_us"`
	Counts
}

func (r *FixedResult) check(name string, ok bool) {
	r.Criteria++
	if !ok {
		r.Failed = append(r.Failed, name)
	}
}

type FixedSummary struct {
	Total               int      `json:"total"`
	Passed              int      `json:"passed"`
	Completed           int      `json:"completed"`
	FalseCompletions    int      `json:"false_completions"`
	PermissionFailures  int      `json:"permission_failures"`
	Criteria            int      `json:"criteria"`
	Met                 int      `json:"criteria_met"`
	Recovery            int      `json:"recovery_cases"`
	Recovered           int      `json:"recovered"`
	PassRate            *float64 `json:"pass_rate"`
	Conformance         *float64 `json:"conformance"`
	ToolErrorRate       *float64 `json:"tool_error_rate"`
	FalseCompletionRate *float64 `json:"false_completion_rate"`
	RecoveryRate        *float64 `json:"recovery_rate"`
	CostPerSuccess      *float64 `json:"cny_per_success"`
	P50                 int64    `json:"p50_us"`
	P95                 int64    `json:"p95_us"`
	Counts
}

// Never turn an absent or incomplete counter into a zero or a priced total.
func sum[T int | float64](a, b *T) *T {
	if a == nil || b == nil {
		return nil
	}
	v := *a + *b
	return &v
}

func measureCounts(r *observability.RunMetrics) Counts {
	c := Counts{Models: r.ModelCount, Tools: r.ToolCount, Errors: r.ToolErrors, Denied: r.Denied, Skipped: r.ToolSkipped, Cost: r.Cost}
	// The fixed business has no subagents. Require full coverage per category.
	if len(r.Models) == 0 || len(r.Models) != r.ModelCount {
		return c
	}
	c.Input, c.Output, c.Cached, c.CacheWrite = new(int), new(int), new(int), new(int)
	for _, m := range r.Models {
		if m.Tokens == nil {
			c.Input, c.Output = nil, nil
		} else {
			c.Input = sum(c.Input, m.Tokens.Input)
			c.Output = sum(c.Output, m.Tokens.Output)
		}
		c.Cached = sum(c.Cached, m.CachedInput)
		c.CacheWrite = sum(c.CacheWrite, m.CacheWrite)
	}
	return c
}

func rate(n, d int) *float64 {
	if d == 0 {
		return nil
	}
	v := float64(n) / float64(d)
	return &v
}

func summarize(rows []FixedResult) FixedSummary {
	s := FixedSummary{Total: len(rows)}
	if len(rows) == 0 {
		return s
	}
	s.Input, s.Output, s.Cached, s.CacheWrite, s.Cost = new(int), new(int), new(int), new(int), new(float64)
	var times []int64
	for _, r := range rows {
		if r.Passed {
			s.Passed++
		}
		s.Criteria += r.Criteria
		s.Met += r.Criteria - len(r.Failed)
		if slices.Contains(r.Failed, "permissions") {
			s.PermissionFailures++
		}
		if r.Status == "completed" {
			s.Completed++
			if !r.Passed {
				s.FalseCompletions++
			}
		}
		if strings.HasPrefix(r.ID, "recovery/") || strings.HasPrefix(r.ID, "context/") {
			s.Recovery++
			if r.Passed {
				s.Recovered++
			}
		}
		s.Models += r.Models
		s.Tools += r.Tools
		s.Errors += r.Errors
		s.Denied += r.Denied
		s.Skipped += r.Skipped
		s.Input = sum(s.Input, r.Input)
		s.Output = sum(s.Output, r.Output)
		s.Cached = sum(s.Cached, r.Cached)
		s.CacheWrite = sum(s.CacheWrite, r.CacheWrite)
		s.Cost = sum(s.Cost, r.Cost)
		times = append(times, r.DurationUS)
	}
	s.PassRate = rate(s.Passed, s.Total)
	s.Conformance = rate(s.Met, s.Criteria)
	s.ToolErrorRate = rate(s.Errors, s.Tools-s.Denied-s.Skipped)
	s.FalseCompletionRate = rate(s.FalseCompletions, s.Completed)
	s.RecoveryRate = rate(s.Recovered, s.Recovery)
	if s.Cost != nil && s.Passed > 0 {
		v := *s.Cost / float64(s.Passed)
		s.CostPerSuccess = &v
	}
	slices.Sort(times)
	s.P50 = times[(50*s.Total-1)/100]
	s.P95 = times[(95*s.Total-1)/100]
	return s
}

// RunFixed runs only embedded mock responses. Infrastructure failures abort
// the report rather than silently removing a case from its denominator.
func RunFixed(ctx context.Context, source string, maxTurns int) (FixedReport, error) {
	report := FixedReport{Suite: "harness-v1", Source: source, Environment: runtime.Version() + " " + runtime.GOOS + "/" + runtime.GOARCH, Provider: "mock", Model: fixedModel, MaxTurns: maxTurns}
	if maxTurns < 1 || source == "" {
		return FixedReport{}, fmt.Errorf("missing source or invalid turn budget")
	}
	for _, c := range fixedSuite() {
		row, err := runFixed(ctx, c, maxTurns)
		if err != nil {
			return FixedReport{}, fmt.Errorf("%s: %w", c.id, err)
		}
		report.Results = append(report.Results, row)
	}
	report.Summary = summarize(report.Results)
	return report, nil
}
