package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
)

func TestWebReadPlatformPathsAliasesAndCrossWorkspace(t *testing.T) {
	root := t.TempDir()
	first, second := filepath.Join(root, "first"), filepath.Join(root, "second")
	for _, dir := range []string{first, second, filepath.Join(first, ".claw", "sessions"), filepath.Join(first, ".claw", "traces"), filepath.Join(first, ".claw", "sessions-backup")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{
		filepath.Join(first, "readme.txt"):                           "a\nb\nc\n",
		filepath.Join(second, "private.txt"):                         "SECOND_WORKSPACE_SENTINEL",
		filepath.Join(first, ".claw", "sessions", "other.jsonl"):     "SESSION_SENTINEL",
		filepath.Join(first, ".claw", "traces", "other.json"):        "TRACE_SENTINEL",
		filepath.Join(first, ".claw", "sessions-backup", "safe.txt"): "boundary allowed",
	} {
		if err := os.WriteFile(name, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(first, ".claw", "sessions"), filepath.Join(first, "session-alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(second, "private.txt"), filepath.Join(first, "external-alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(second, "private.txt"), filepath.Join(first, "external-hardlink")); err != nil {
		t.Fatal(err)
	}
	tool := newWorkspaceReadTool(first)
	for _, name := range []string{
		".claw/sessions/other.jsonl", "./.claw/sessions/other.jsonl", "nested/../.claw/sessions/other.jsonl",
		".claw/traces/other.json", ".claw\\traces\\other.json", ".ClAw/TrAcEs/other.json",
		"session-alias/other.jsonl", "external-alias", "external-hardlink", "../second/private.txt", filepath.Join(second, "private.txt"),
	} {
		args, _ := json.Marshal(map[string]string{"path": name})
		output, err := tool.Execute(context.Background(), args)
		if err == nil || output != "" || errkind.Of(err) != errkind.Denied {
			t.Fatalf("unsafe path was not denied: %s", name)
		}
		if strings.Contains(err.Error(), root) || strings.Contains(err.Error(), "SENTINEL") {
			t.Fatal("denial leaked internal data")
		}
	}
	for _, name := range []string{"readme.txt", "./readme.txt", ".claw/sessions-backup/safe.txt"} {
		args, _ := json.Marshal(map[string]string{"path": name})
		if output, err := tool.Execute(context.Background(), args); err != nil || output == "" {
			t.Fatal("safe boundary path refused")
		}
	}
	output, err := tool.Execute(context.Background(), json.RawMessage(`{"path":"readme.txt","start_line":2,"end_line":2}`))
	if err != nil || output != "b" {
		t.Fatal("line selection regressed")
	}
	// A second independently bound tool cannot see the first session's files.
	other := newWorkspaceReadTool(second)
	if _, err := other.Execute(context.Background(), json.RawMessage(`{"path":"../first/readme.txt"}`)); err == nil {
		t.Fatal("same-user sessions share a tool boundary")
	}
}

func TestWebBusinessOnlyRegistersConfinedRead(t *testing.T) {
	b := chatBusiness()
	registered := b.Tools(t.TempDir())
	if len(registered) != 1 || registered[0].Name() != "read_file" || b.EnableSubagent || b.Prompt.Dynamic != nil {
		t.Fatal("Web gained unapproved tools or unconfined project prompt reads")
	}
	for _, tc := range []struct {
		tool, path string
		allowed    bool
	}{
		{"read_file", "readme.txt", true}, {"read_file", ".claw/sessions/other.jsonl", false},
		{"read_file", "a/../.claw/traces/trace.json", false}, {"read_file", ".claw/ſessions/other.jsonl", false}, {"read_file", "../other/file", false},
		{"bash", "readme.txt", false}, {"write_file", "readme.txt", false}, {"edit_file", "readme.txt", false},
		{"spawn_subagent", "readme.txt", false}, {"mcp_read", "readme.txt", false},
	} {
		args, _ := json.Marshal(map[string]string{"path": tc.path})
		verdict := b.Policy(context.Background(), policy.Call{Known: true, Tool: tc.tool, Arguments: args})
		if (verdict.Decision == policy.Allow) != tc.allowed {
			t.Fatal("Web policy failed closed-list/platform-path rule")
		}
	}
	args := json.RawMessage(`{"path":"readme.txt"}`)
	if b.Policy(context.Background(), policy.Call{Known: true, Tool: "read_file", SideEffect: true, Arguments: args}).Decision != policy.Deny {
		t.Fatal("side-effect metadata ignored")
	}
	if b.Policy(context.Background(), policy.Call{Known: false, Tool: "read_file", Arguments: args}).Decision != policy.Deny {
		t.Fatal("unregistered tool admitted")
	}
}
