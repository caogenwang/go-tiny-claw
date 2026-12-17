package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/engine"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
	imageprovider "github.com/caogenwang/go-tiny-claw/internal/provider/image"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

func testPNG(t *testing.T) []byte {
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 16, 9))); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestVerificationContent(t *testing.T) {
	img := testPNG(t)
	for _, tc := range []struct {
		kind string
		body []byte
		code string
	}{
		{"text", []byte("交付"), "ok"},
		{"text", []byte(" \n"), "invalid_text"},
		{"text", []byte{0xff}, "invalid_text"},
		{"text", []byte("x\x00"), "invalid_text"},
		{"json", []byte(`{"key":false}`), "ok"},
		{"json", []byte(`[]`), "missing_field"},
		{"json", []byte(`{} {}`), "invalid_json"},
		{"json", []byte(`{"key":`), "invalid_json"},
		{"json", []byte("\"\xff\""), "invalid_json"},
		{"png", img, "ok"},
		{"png", img[:len(img)-5], "invalid_png"},
		{"png", append(bytes.Clone(img), 0), "invalid_png"},
		{"png", []byte("not a PNG"), "invalid_png"},
	} {
		plan := VerificationPlan{Kind: tc.kind}
		if tc.kind == "json" {
			plan.RequiredKeys = []string{"key"}
		}
		got := plan.Check(tc.body)
		if got.Code != tc.code || (got.Status == session.Passed) != (tc.code == "ok") {
			t.Fatal(tc.kind, tc.code, got)
		}
	}
}

type repairProvider struct {
	t     *testing.T
	calls int
	next  string
}

func (p *repairProvider) Generate(_ context.Context, history []schema.Message, defs []schema.ToolDefinition) (*schema.Message, error) {
	p.calls++
	m := &schema.Message{Role: schema.RoleAssistant, Content: `{}`, Usage: &schema.Usage{CompletionTokens: 1}}
	if p.calls == 1 {
		return m, nil
	}
	last := history[len(history)-1]
	if p.calls != 2 || len(defs) != 0 || last.Role != schema.RoleUser || !strings.Contains(last.Content, `"code":"missing_field"`) || !strings.Contains(last.Content, `"field":"private_key_name"`) {
		p.t.Fatalf("bad repair %d: %v, %v", p.calls, last, defs)
	}
	m.Content = p.next
	if p.next == "tool" {
		m.ToolCalls = []schema.ToolCall{{ID: "x", Name: "write_file", Arguments: json.RawMessage(`{"path":"replayed","content":"no"}`)}}
	}
	return m, nil
}

func TestVerificationRepair(t *testing.T) {
	for _, tc := range []struct {
		name, next                    string
		repairs, turns, tokens, calls int
		status                        string
		cause                         error
	}{
		{"fixed", `{"private_key_name":1}`, 1, 3, 0, 2, session.Passed, nil},
		{"disabled", "", 0, 3, 0, 1, session.Failed, engine.ErrVerification},
		{"exhausted", "still broken", 1, 3, 0, 2, session.Failed, engine.ErrVerification},
		{"tool denied", "tool", 1, 3, 0, 2, session.Failed, engine.ErrVerification},
		{"turn budget", "", 1, 1, 0, 1, session.Failed, engine.ErrMaxTurnsExceeded},
		{"token budget", "", 1, 3, 1, 1, session.Failed, engine.ErrBudgetExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			b := writeFileBusiness()
			b.Policy = policy.AllowAll
			p := &repairProvider{t: t, next: tc.next}
			plan := &VerificationPlan{Kind: "json", RequiredKeys: []string{"private_key_name"}, MaxRepairs: tc.repairs}
			res, err := Run(t.Context(), b, Options{WorkDir: dir, Model: "m", SessionID: "s", Prompt: "json", Provider: p, MaxTurns: tc.turns, MaxTokens: tc.tokens, Verification: plan})
			if !errors.Is(err, tc.cause) || res == nil || res.Run == nil {
				t.Fatal(err, res)
			}
			defer res.Session.Close()
			r := res.Run
			if r.Verification != tc.status || (r.Status == "completed") != (tc.cause == nil) || r.ModelCount != tc.calls || p.calls != tc.calls || res.Usage.CompletionTokens != tc.calls {
				t.Fatal(err, r)
			}
			if tc.next == "tool" && (r.Denied != 1 || r.Checks != 1) {
				t.Fatal(r)
			}
			if _, err := os.Stat(filepath.Join(dir, "replayed")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("replayed", err)
			}
			raw, _ := json.Marshal(r)
			if bytes.Contains(raw, []byte("private_key_name")) {
				t.Fatal("feedback leaked to run metrics")
			}
			events, err := res.Session.Events(t.Context())
			mustRecord(t, err)
			ends, checks := 0, 0
			for _, ev := range events {
				if ev.Type == session.TypeSessionEnd {
					ends++
				}
				if ev.Type == session.TypeTurnEnd {
					var d session.TurnEnd
					mustRecord(t, ev.Decode(&d))
					if d.Verification != nil {
						checks++
					}
				}
			}
			if ends != 1 || checks != r.Checks {
				t.Fatal(ends, checks, r)
			}
			state, err := session.DeriveTaskState(events)
			if err != nil || state.Verification == nil || state.Verification.Status != tc.status {
				t.Fatal(state, err)
			}
		})
	}
}

func TestVerificationLocal(t *testing.T) {
	dir := t.TempDir()
	b := writeFileBusiness()
	b.Policy = policy.AllowAll
	plan := &VerificationPlan{Kind: "json", File: "out.json", RequiredKeys: []string{"ok"}}
	opts := Options{WorkDir: dir, Model: "m", SessionID: "s", Prompt: "write", Provider: &toolProvider{tool: "write_file", args: `{"path":"out.json","content":"{\"ok\":true}"}`}, Verification: plan}
	res, err := Run(t.Context(), b, opts)
	if err != nil || res.Run.Verification != session.Passed {
		t.Fatal(res, err)
	}
	mustRecord(t, res.Session.Close())
	opts.Provider = &toolProvider{}
	plan.File = "missing.json"
	res, err = Run(t.Context(), b, opts)
	if !errors.Is(err, engine.ErrVerification) || !strings.Contains(err.Error(), "missing") || res.Run.Status != "failed" {
		t.Fatal(res, err)
	}
	mustRecord(t, res.Session.Close())
	opts.Verification = nil
	res, err = Run(t.Context(), b, opts)
	if err != nil || res.Run.Verification != session.NotApplicable || res.Run.Checks != 0 {
		t.Fatal(res, err)
	}
	mustRecord(t, res.Session.Close())
	raw, err := os.ReadFile(filepath.Join(dir, "out.json"))
	if err != nil || string(raw) != `{"ok":true}` {
		t.Fatal(err, string(raw))
	}
	mustRecord(t, os.Symlink("out.json", filepath.Join(dir, "sym")))
	mustRecord(t, os.Link(filepath.Join(dir, "out.json"), filepath.Join(dir, "link")))
	mustRecord(t, os.WriteFile(filepath.Join(dir, "large"), make([]byte, tools.MaxImageBytes+1), 0600))
	for name, code := range map[string]string{"sym": "denied", "link": "denied", "../out": "denied", "/tmp/out": "denied", ".": "denied", ".claw/sessions/s.jsonl": "denied", "large": "too_large"} {
		plan.File = name
		if v := plan.verify(t.Context(), dir, session.TaskState{}, `{"ok":true}`); v.Code != code {
			t.Fatal(name, v)
		}
	}
	opts.Verification = plan
	opts.OpenSession = func(context.Context) (*session.Session, bool, error) {
		t.Fatal("custom resource opened")
		return nil, false, nil
	}
	if res, err := Run(t.Context(), b, opts); err == nil || res != nil {
		t.Fatal("custom session allowed a local read")
	}
}

func TestVerificationGeneratedImage(t *testing.T) {
	img := testPNG(t)
	for _, tc := range []struct{ name, status, code string }{
		{"valid", session.Passed, "ok"},
		{"metadata", session.Unverifiable, "no_reader"},
		{"size", session.Failed, "wrong_size"},
		{"mismatch", session.Failed, "metadata_mismatch"},
		{"truncated", session.Failed, "invalid_png"},
		{"foreign owner", session.Failed, "denied"},
		{"missing", session.Failed, "missing"},
		{"reader", session.Unverifiable, "read_error"},
		{"panic", session.Unverifiable, "validator_error"},
		{"late", session.Unverifiable, "timeout"},
		{"cancel", session.Unverifiable, "canceled"},
		{"invalid id", session.Failed, "invalid_reference"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			a := imageprovider.Artifact{ID: "private_id", Type: "image", Format: "png", Status: "completed", Width: 16, Height: 9, Bytes: len(img)}
			if tc.name == "invalid id" {
				a.ID = "../foreign"
			}
			if tc.name == "mismatch" {
				a.Bytes++
			}
			b := business.Business{Policy: policy.AllowAll, Tools: func(string) []tools.BaseTool {
				return []tools.BaseTool{tools.NewGenerateImageTool(imageprovider.StaticProvider{Artifact: a}, nil, nil)}
			}}
			p := &toolProvider{tool: "generate_image", args: `{"prompt":"test","format":"png","aspect_ratio":"16:9","resolution":"2K"}`}
			plan := &VerificationPlan{Kind: "png", Generated: true, Width: 16, Height: 9}
			if tc.name == "size" {
				plan.Width++
			}
			if tc.name == "late" {
				plan.Timeout = 20 * time.Millisecond
			}
			reads := 0
			if tc.name != "metadata" {
				plan.ReadImage = func(ctx context.Context, run, id string) ([]byte, error) {
					reads++
					if run != "current" || id != "private_id" {
						t.Fatal(run, id)
					}
					switch tc.name {
					case "truncated":
						return img[:len(img)-1], nil
					case "foreign owner":
						return img, os.ErrPermission
					case "missing":
						return nil, os.ErrNotExist
					case "reader":
						return img, errors.New("private reader detail")
					case "panic":
						panic("private reader detail")
					case "late":
						<-ctx.Done()
					case "cancel":
						cancel()
					}
					return img, nil
				}
			}
			opts := Options{WorkDir: t.TempDir(), Model: "m", SessionID: "s", RunID: "current", Prompt: "image", Provider: p, Verification: plan}
			res, err := Run(ctx, b, opts)
			if (err == nil) != (tc.status == session.Passed) || res == nil || res.Run == nil || res.Run.Verification != tc.status || res.Run.Checks != 1 || res.Run.ToolCount != 1 || p.calls != 2 || reads > 1 {
				t.Fatal(res, err, reads)
			}
			if err != nil && (!errors.Is(err, engine.ErrVerification) || strings.Contains(err.Error(), "private") || !strings.Contains(err.Error(), tc.code)) {
				t.Fatal(err)
			}
			if tc.name == "cancel" && (!errors.Is(err, context.Canceled) || res.Run.Status != "canceled") {
				t.Fatal(err, res.Run)
			}
			raw, _ := json.Marshal(res.Run)
			if bytes.Contains(raw, []byte("private")) {
				t.Fatal("private receipt leaked")
			}
			mustRecord(t, res.Session.Close())
			state, err := InspectLocalTask(opts.WorkDir, "s", nil, nil)
			mustRecord(t, err)
			if state.Verification == nil || state.Verification.Code != tc.code || len(state.Operations) != 1 {
				t.Fatal(state)
			}
			if tc.name != "invalid id" && (state.Operations[0].Image == nil || state.Verification.SourceSeq != state.Operations[0].ResultSeq || state.Operations[0].Status != "success") {
				t.Fatal("lost source", state)
			}
		})
	}
}
