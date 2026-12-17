package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/session"
)

func TestInspectTaskCLI(t *testing.T) {
	// Run the actual flag parsing and exit paths without changing the parent process.
	if os.Getenv("CLAW_TEST_INSPECT_CHILD") == "1" {
		os.Args = flag.Args()
		flag.CommandLine = flag.NewFlagSet("claw", flag.ExitOnError)
		main()
		os.Exit(0)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, ".claw", "sessions", "s.jsonl")
	s, err := session.Start(path, "s", dir, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, err := range []error{
		s.AppendSystemPrompt("fixture prompt"),
		s.StartRun(1, nil, "run", &session.RunConfig{Model: "fixture"}),
		s.AppendUserMessage("inspect only"),
		s.CheckpointTurn(1, session.ReasonContinue),
		s.Close(),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	before := append(raw, `{"seq":`...)
	if err := os.WriteFile(path, before, 0600); err != nil {
		t.Fatal(err)
	}
	run := func(extra ...string) *exec.Cmd {
		args := []string{"-test.run=^TestInspectTaskCLI$", "--", "claw", "-inspect-task", "-dir", dir, "-session", "s", "-base-url", "http://127.0.0.1:1/v1"}
		cmd := exec.CommandContext(t.Context(), os.Args[0], append(args, extra...)...)
		cmd.Env = append(os.Environ(), "CLAW_TEST_INSPECT_CHILD=1")
		return cmd
	}
	out, err := run().Output()
	if err != nil {
		t.Fatal(err)
	}
	var state session.TaskState
	if err := json.Unmarshal(out, &state); err != nil || state.RunID != "run" || !state.NeedsReview() || state.Checkpoint == nil || state.Checkpoint.Goal != "inspect only" {
		t.Fatalf("unexpected inspection output: %s (%v)", out, err)
	}
	for _, opt := range []string{"-prompt", "-mcp-server"} {
		out, err := run(opt, "unused-fixture").CombinedOutput()
		if err == nil || !bytes.Contains(out, []byte("只读检查不能同时指定")) {
			t.Fatalf("expected %s to be rejected before execution: %s (%v)", opt, out, err)
		}
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("inspection changed the log: %v", err)
	}
}
