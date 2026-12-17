package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
)

func TestVerificationCLI(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"candidate-marker"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	for _, kind := range []string{"text", "json", "png"} {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestInspectTaskCLI$", "--", "claw", "-dir", t.TempDir(), "-prompt", "fixture", "-base-url", srv.URL+"/v1", "-model", "fixture", "-verify", kind)
		cmd.Env = []string{"CLAW_TEST_INSPECT_CHILD=1", "CLAW_API_KEY=fixture"}
		raw, err := cmd.CombinedOutput()
		switch kind {
		case "text":
			if err != nil || !bytes.Contains(raw, []byte("产物验证: passed")) || !bytes.Contains(raw, []byte("candidate-marker")) {
				t.Fatal(string(raw), err)
			}
		case "json":
			if err == nil || !bytes.Contains(raw, []byte("invalid_json")) || bytes.Contains(raw, []byte("candidate-marker")) {
				t.Fatal(string(raw), err)
			}
		case "png":
			if err == nil || !bytes.Contains(raw, []byte("产物验证参数不合法")) {
				t.Fatal(string(raw), err)
			}
		}
	}
	if calls.Load() != 2 {
		t.Fatal(calls.Load())
	}
}
