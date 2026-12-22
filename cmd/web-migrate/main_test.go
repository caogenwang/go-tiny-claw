package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func TestArgumentsAndHelp(t *testing.T) {
	const private = "private-test-marker"
	for _, tc := range []struct {
		name string
		args []string
		code int
	}{
		{"help", []string{"-h"}, 0},
		{"empty", nil, 2},
		{"parse error omits raw value", []string{"-apply=" + private}, 2},
		{"trailing argument omitted", []string{"-schema", "claw", private}, 2},
		{"relative file", []string{"-schema", "claw", "-dsn-file", "relative"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, diagnostics bytes.Buffer
			if got := run(t.Context(), tc.args, &out, &diagnostics); got != tc.code {
				t.Fatalf("exit code %d, want %d", got, tc.code)
			}
			if !strings.Contains(out.String()+diagnostics.String(), "without applying migrations") || strings.Contains(diagnostics.String(), private) {
				t.Fatal("missing safety guidance or leaked raw argument")
			}
		})
	}
}

func TestAbsentCredentialsDoNotEchoPath(t *testing.T) {
	root := t.TempDir()
	args := []string{"-dsn-file", filepath.Join(root, "private-connection"), "-schema", "claw", "-corpora-root", root, "-workspaces-root", root, "-trace-root", root, "-apply"}
	var out, diagnostics bytes.Buffer
	if code := run(t.Context(), args, &out, &diagnostics); code != 1 || out.Len() != 0 || strings.Contains(diagnostics.String(), root) {
		t.Fatal("missing credentials must fail without echoing the private path")
	}
}
