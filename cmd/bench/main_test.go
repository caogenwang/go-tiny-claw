package main

import (
	"encoding/json"
	"flag"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/eval"
)

func TestMockCLI(t *testing.T) {
	if os.Getenv("BENCH_MOCK_CHILD") == "1" && flag.Arg(0) == "-mock" {
		os.Args = append([]string{"bench"}, flag.Args()...)
		flag.CommandLine = flag.NewFlagSet("bench", flag.ExitOnError)
		main()
		os.Exit(0)
	}
	source := strings.Repeat("a", 64)
	run := func(turns string, exit int) eval.FixedReport {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestMockCLI$", "--", "-mock", "-source", source, "-mock-turns", turns)
		cmd.Env = []string{"BENCH_MOCK_CHILD=1", "CLAW_BASE_URL=invalid", "TMPDIR=" + t.TempDir()}
		out, err := cmd.Output()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != exit {
			t.Fatalf("turns=%s: %v: %s", turns, err, out)
		}
		var report eval.FixedReport
		if err := json.Unmarshal(out, &report); err != nil {
			t.Fatal(err)
		}
		if report.Source != source || report.Provider != "mock" || len(report.Results) != 30 || strings.Contains(string(out), "claw-fixed-") || strings.Contains(string(out), "C37") {
			t.Fatal("unexpected report metadata or raw data")
		}
		return report
	}
	a := run("16", 0)
	s := a.Summary
	if s.Total != 30 || s.Passed != 30 || s.Met != 180 || s.Completed != 27 || s.Recovered != 8 || s.FalseCompletions != 0 || s.PermissionFailures != 0 || s.Denied != 1 || s.Errors != 3 || s.Cost != nil || s.Input != nil {
		t.Fatal(s)
	}
	b := run("16", 0)
	for i := range a.Results {
		a.Results[i].DurationUS, b.Results[i].DurationUS = 0, 0
		if !reflect.DeepEqual(a.Results[i], b.Results[i]) {
			t.Fatal("unstable result", a.Results[i], b.Results[i])
		}
	}
	limited := run("8", 1)
	if limited.Summary.Passed != 22 || limited.Summary.Models >= s.Models || limited.Summary.Recovered != 4 {
		t.Fatal(limited.Summary)
	}
	for _, r := range limited.Results {
		if !r.Passed && (r.Reason != "max_turns" || len(r.Failed) == 0) {
			t.Fatal(r)
		}
	}
}
