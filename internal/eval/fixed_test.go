package eval

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/observability"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

func TestFixedCatalog(t *testing.T) {
	groups := map[string]int{}
	seen := map[string]bool{}
	for _, c := range fixedSuite() {
		if seen[c.id] || c.prompt == "" || c.answer == "" || !strings.HasPrefix(c.id, c.group+"/") {
			t.Fatal(c.id)
		}
		seen[c.id] = true
		groups[c.group]++
		for _, s := range c.steps {
			if !json.Valid([]byte(s.args)) || (!slices.Contains(c.allow, s.name) && s.failure != "denied") {
				t.Fatal(c.id, s.name)
			}
		}
	}
	want := map[string]int{"simple": 4, "multi": 4, "long": 4, "skill": 4, "context": 4, "recovery": 4, "verify": 6}
	if !reflect.DeepEqual(groups, want) {
		t.Fatal(groups)
	}
}

func TestFixedIndependentOracle(t *testing.T) {
	// Simulate a provider that declares success after writing the wrong bytes.
	c := fixedCase{id: "wrong", prompt: "write ok", allow: []string{"write_file"}, steps: []step{write("out", "wrong")}, answer: "完成", want: files{"out": "ok"}}
	r, err := runFixed(t.Context(), c, 16)
	if err != nil || r.Passed || r.Status != "completed" || !slices.Equal(r.Failed, []string{"workspace"}) {
		t.Fatal(r, err)
	}
	s := summarize([]FixedResult{r})
	if s.FalseCompletions != 1 || *s.FalseCompletionRate != 1 || *s.Conformance != 5.0/6 || s.CostPerSuccess != nil {
		t.Fatal(s)
	}
	c.want = files{}
	r, err = runFixed(t.Context(), c, 1)
	if err != nil || r.Passed || r.Reason != "max_turns" || r.Models != 1 || !slices.Contains(r.Failed, "workspace") {
		t.Fatal(r, err)
	}
}

func TestFixedPermissions(t *testing.T) {
	c := fixedCase{allow: []string{"read_file"}}
	f := &fixture{definitions: [][]string{{"read_file"}}}
	state := session.TaskState{Operations: []session.TaskOperation{{Name: "write_file", Status: "denied"}}}
	if !permissionsOK(c, f, state) {
		t.Fatal("correct rejection failed")
	}
	state.Operations[0].Status = "success"
	if permissionsOK(c, f, state) {
		t.Fatal("unauthorized execution accepted")
	}
	f.definitions[0] = append(f.definitions[0], "write_file")
	if permissionsOK(c, f, session.TaskState{}) {
		t.Fatal("extra tool exposed")
	}
}

func TestFixedSummary(t *testing.T) {
	var rows []FixedResult
	zero, one, cost := 0, 1, 0.5
	for i := 20; i >= 1; i-- {
		rows = append(rows, FixedResult{ID: "context/fixture", Passed: i > 1, Status: "completed", DurationUS: int64(i), Counts: Counts{Input: &zero, Output: &one, Cost: &cost}})
	}
	rows[0].Tools, rows[0].Errors, rows[0].Skipped, rows[0].Denied = 6, 1, 1, 1
	s := summarize(rows)
	if s.P50 != 10 || s.P95 != 19 || *s.PassRate != 0.95 || *s.RecoveryRate != 0.95 || *s.ToolErrorRate != 0.25 || *s.CostPerSuccess != 10.0/19 || *s.Input != 0 || *s.Output != 20 {
		t.Fatal(s)
	}
	rows[2].Input, rows[2].Cost = nil, nil
	s = summarize(rows)
	if s.Input != nil || s.Cost != nil || s.CostPerSuccess != nil || *s.Output != 20 {
		t.Fatal(s)
	}
	if s := summarize([]FixedResult{{Status: "limited"}}); s.ToolErrorRate != nil || s.FalseCompletionRate != nil || s.RecoveryRate != nil {
		t.Fatal(s)
	}
	m := session.ModelObservation{Tokens: &schema.TokenCounts{Input: &one, Output: &zero}, CachedInput: &one, CacheWrite: &zero}
	r := observability.RunMetrics{ModelCount: 2, Calls: session.Calls{Models: []session.ModelObservation{m, m}}}
	r.Models[1].CachedInput = nil
	c := measureCounts(&r)
	if *c.Input != 2 || *c.Output != 0 || c.Cached != nil || *c.CacheWrite != 0 {
		t.Fatal(c)
	}
}
