package main

import workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"

// Compatibility names for the existing Web business/tests. Both the HTTP
// boundary and durable executor now use the same confined platform reader.
const maxWebReadBytes = workspace.MaxReadBytes

type workspaceReadTool = workspace.ReadTool

func newWorkspaceReadTool(workDir string) *workspaceReadTool {
	return workspace.NewReadTool(workDir)
}

func webSliceLines(text string, start, end int) string {
	return workspace.SliceReadLines(text, start, end)
}
