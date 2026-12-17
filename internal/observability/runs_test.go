package observability

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

func TestRunDerivationAcrossLegacyAndIncompletePrefix(t *testing.T) {
	events := fixture(t)
	if len(DeriveRuns(events)) != 0 {
		t.Fatal("legacy data acquired synthetic runs")
	}
	appendEvent := func(typ string, data any) {
		events = append(events, event(t, int64(len(events)+1), typ, time.Unix(100, 0), data))
	}
	start := time.Unix(30, 0).UTC()
	zero, n := 0, 42
	m := session.ModelObservation{Phase: "action", Model: "glm-4.5-air", Source: "provider", Tokens: &schema.TokenCounts{Input: &n, Output: &zero}, Interval: session.Interval{Started: start, Ended: start.Add(2 * time.Second), DurationMS: 2000}}
	appendEvent(session.TypeTurnStart, session.TurnStart{Turn: 3, RunStart: true, RunID: "abandoned"})
	appendEvent(session.TypeAssistantMessage, session.AssistantMessage{Models: []session.ModelObservation{m}})
	appendEvent(session.TypeTurnStart, session.TurnStart{Turn: 4, RunStart: true, RunID: "current"})
	appendEvent(session.TypeAssistantMessage, session.AssistantMessage{Models: []session.ModelObservation{m}})
	appendEvent(session.TypeTurnEnd, session.TurnEnd{Turn: 4, Reason: session.ReasonModelStopped})
	appendEvent(session.TypeSessionEnd, session.SessionEnd{Reason: session.ReasonModelStopped, Run: &session.RunOutcome{ID: "current", Status: "completed", Reason: "normal"}, Usage: session.Usage{PromptTokens: 999}})
	var legacy struct {
		Reason string        `json:"reason"`
		Usage  session.Usage `json:"usage"`
	}
	if err := json.Unmarshal(events[len(events)-1].Data, &legacy); err != nil || legacy.Reason != "model_stopped" || legacy.Usage.PromptTokens != 999 {
		t.Fatal(legacy, err)
	}
	trace := DeriveTrace(events)
	if len(trace.Runs) != 1 {
		t.Fatal(trace.Runs)
	}
	r := trace.Runs[0]
	if r.ID != "current" || r.ModelCount != 1 || r.Turns != 1 || r.Input == nil || *r.Input != 42 || r.Output == nil || *r.Output != 0 || r.Cost == nil || *r.Cost != CostCNY(m.Model, 42, 0) {
		t.Fatalf("incorrect totals: %+v", r)
	}
	span := trace.Children[len(trace.Children)-1].Children[0]
	if !span.StartTime.Equal(start) || span.DurationMs != 2000 {
		t.Fatal("span inferred from event instead of provider", span)
	}
}

func TestRunCacheOnlyUsage(t *testing.T) {
	zero, n := 0, 5
	for _, m := range []session.ModelObservation{{CachedInput: &zero}, {CacheWrite: &n}} {
		var r RunMetrics
		r.Models = []session.ModelObservation{m}
		r.total()
		if r.Availability != "partial" || r.Input != nil || r.Output != nil || r.Cost != nil {
			t.Fatalf("cache-only usage: %+v", r)
		}
	}
}

func TestRunIncompleteUsageNeverPriced(t *testing.T) {
	zero, n := 0, 5
	for _, tc := range []struct {
		name, model, status string
		tokens              *schema.TokenCounts
		cached              *int
	}{
		{"explicit-zero", "glm-4.5-air", "partial", &schema.TokenCounts{Input: &zero}, nil},
		{"missing", "glm-4.5-air", "unavailable", nil, nil},
		{"unknown-price", "unknown", "provider", &schema.TokenCounts{Input: &zero, Output: &n}, nil},
		{"cache-price", "glm-4.5-air", "provider", &schema.TokenCounts{Input: &n, Output: &zero}, &n},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var r RunMetrics
			r.Models = []session.ModelObservation{{Model: tc.model, Tokens: tc.tokens, CachedInput: tc.cached}}
			r.total()
			if r.Availability != tc.status || r.Cost != nil {
				t.Fatal(r)
			}
			if tc.status == "partial" && (r.Input == nil || *r.Input != 0 || r.Output != nil) {
				t.Fatal(r)
			}
		})
	}
}
