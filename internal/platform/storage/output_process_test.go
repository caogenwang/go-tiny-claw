//go:build linux || darwin

package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
)

type webProcessFixture struct {
	start   func() *outputProcess
	roots   workspace.Roots
	traces  string
	full    []byte
	other   auth.Principal
	runtime map[string]any
	blocked <-chan struct{}
	unblock func()
}

// Build the production binary with a private workspace and a loopback chat model.
func newWebProcessFixture(t *testing.T, d *DB, business bool) webProcessFixture {
	t.Helper()
	base := t.TempDir()
	bin := filepath.Join(base, "web")
	if out, err := exec.Command("go", "build", "-o", bin, "../../../cmd/web").CombinedOutput(); err != nil {
		t.Fatalf("build: %s", out)
	}
	roots := workspace.Roots{Corpora: filepath.Join(base, "corpora"), Workspaces: filepath.Join(base, "workspaces"), State: filepath.Join(base, "state")}
	traces := filepath.Join(base, "traces")
	source := filepath.Join(roots.Corpora, "fixture")
	for _, path := range []string{roots.Corpora, roots.Workspaces, roots.State, traces, source} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	full := bytes.Repeat([]byte("fixture output\n"), 1000)
	if err := os.WriteFile(filepath.Join(source, "sample.txt"), full, 0400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(source, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(source, 0700); err != nil {
			t.Error(err)
		}
	})
	digest, err := workspace.Fingerprint(context.Background(), source, workspace.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	blocked, release := make(chan struct{}), make(chan struct{})
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Stream   bool
			Tools    []json.RawMessage
			Messages []struct {
				Role    string
				Content json.RawMessage
			}
		}
		if r.URL.Path != "/v1/chat/completions" || json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req) != nil || len(req.Messages) == 0 {
			http.Error(w, "invalid fixture request", 400)
			return
		}
		if last := req.Messages[len(req.Messages)-1]; last.Role == "user" && bytes.Contains(last.Content, []byte("pause-for-state-test")) {
			select {
			case blocked <- struct{}{}:
			case <-release:
			case <-r.Context().Done():
				return
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		hasToolResult := false
		for _, m := range req.Messages {
			if m.Role == "user" && bytes.Equal(m.Content, []byte(`"read fixture"`)) {
				hasToolResult = false
			}
			if m.Role == "tool" {
				hasToolResult = true
			}
		}
		if !req.Stream {
			if len(req.Tools) != 0 {
				t.Error("action did not request a stream")
			}
			io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"先检查 fixture 文件，再给出结果。\n思考末行\n\n"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(data string) { io.WriteString(w, "data: "+data+"\n\n"); w.(http.Flusher).Flush() }
		if hasToolResult {
			send(`{"choices":[{"index":0,"delta":{"role":"assistant","content":"fin"}}]}`)
			select {
			case <-time.After(1200 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
			send(`{"choices":[{"index":0,"delta":{"content":"ished"},"finish_reason":"stop"}]}`)
		} else {
			send(`{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":"}}]}}]}`)
			send(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"sample.txt\"}"}}]},"finish_reason":"tool_calls"}]}`)
		}
		send(`{"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":1}}`)
		send("[DONE]")
	}))
	t.Cleanup(mock.Close)
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	// Keep configuration keys in sync with the operator's checked-in sample.
	example, err := os.ReadFile("../../../docs/web-platform-local.example.json")
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err = json.Unmarshal(example, &cfg); err != nil {
		t.Fatal(err)
	}
	runtime := cfg["runtime"].(map[string]any)
	runtime["thinking"] = true
	if business {
		runtime["business_mock"], runtime["concurrency"] = true, 1
	}
	model := runtime["model"].(map[string]any)
	model["base_url"], model["bounds_verified"], model["name"] = mock.URL+"/v1", true, "fixture-model"
	delete(model, "api_key_file")
	runtime["dsn_file"], runtime["schema"], runtime["trace_root"] = os.Getenv("CLAW_POSTGRES_TEST_DSN_FILE"), strings.Trim(d.schema, `"`), traces
	other := auth.Principal{TenantID: pgOwner.TenantID, UserID: "other_user"}
	cfg["roots"], cfg["local_principals"] = roots, []auth.Principal{pgOwner, other}
	cfg["corpora"] = []workspace.Corpus{{ID: "c_fixture001", Name: "fixture", Version: "v1", SHA256: digest, Directory: "fixture", Readers: []auth.Principal{pgOwner}}}
	start := func() *outputProcess {
		t.Helper()
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		config, err := os.CreateTemp(base, "web-*.json")
		if err != nil {
			t.Fatal(err)
		}
		_, err = config.Write(raw)
		if closeErr := config.Close(); err != nil || closeErr != nil {
			t.Fatal("cannot write private fixture config")
		}
		return startOutputProcess(t, bin, config.Name(), base)
	}
	return webProcessFixture{start: start, roots: roots, traces: traces, full: full, other: other, runtime: runtime, blocked: blocked, unblock: unblock}
}

func TestPostgresWebOutputProcess(t *testing.T) {
	if os.Getenv("CLAW_WEB_PROCESS_TEST") != "1" {
		t.Skip("set CLAW_WEB_PROCESS_TEST=1 with the local test database to run the binary")
	}
	d := postgresFixture(t)
	f := newWebProcessFixture(t, d, false)
	start, roots, traces, full := f.start, f.roots, f.traces, f.full
	other, runtime, blocked, unblock := f.other, f.runtime, f.blocked, f.unblock
	app := start()
	if chrome := os.Getenv("CLAW_WEB_BROWSER_BIN"); chrome != "" {
		t.Run("browser_create_workspace", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "node", "testdata/workspace-browser.mjs", chrome, t.TempDir(), app.origin, filepath.Join(roots.State, "local-login.json"))
			if out, err := cmd.CombinedOutput(); err != nil { // runner only emits fixed stage names, never page data
				t.Fatalf("browser check: %v: %s", err, out)
			}
			var total, ownerCorpus, otherEmpty int
			if err := d.pool.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE tenant_id=$1 AND user_id=$2 AND corpus_id=$4), count(*) FILTER (WHERE tenant_id=$1 AND user_id=$3 AND corpus_id='') FROM `+d.schema+`.web_sessions`, pgOwner.TenantID, pgOwner.UserID, other.UserID, "c_fixture001").Scan(&total, &ownerCorpus, &otherEmpty); err != nil || total != 2 || ownerCorpus != 1 || otherEmpty != 1 {
				t.Fatalf("browser retry/reload or ownership mismatch: total=%d owner-corpus=%d other-empty=%d", total, ownerCorpus, otherEmpty)
			}
		})
		t.Run("browser_conversation", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "node", "testdata/workspace-browser.mjs", chrome, t.TempDir(), app.origin, filepath.Join(roots.State, "local-login.json"), "conversation")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("browser conversation: %v: %s", err, out)
			}
		})
		t.Run("browser_delete_workspace", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "node", "testdata/workspace-browser.mjs", chrome, t.TempDir(), app.origin, filepath.Join(roots.State, "local-login.json"), "delete")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("browser delete: %v: %s", err, out)
			}
		})
		t.Run("browser_session_pages", func(t *testing.T) {
			// Seed this subtest independently of the browser-create scenario.
			app.login(t, roots.State, 0)
			older := app.resourceID(t, "/api/v1/sessions", `{"corpus_id":"c_fixture001"}`, 201)
			for range 20 {
				app.resourceID(t, "/api/v1/sessions", `{}`, 201)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "node", "testdata/workspace-browser.mjs", chrome, t.TempDir(), app.origin, filepath.Join(roots.State, "local-login.json"), "pages", older)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("browser pages: %v: %s", err, out)
			}
		})
	}
	app.login(t, roots.State, 0)
	newSession := func() string {
		sid := app.resourceID(t, "/api/v1/sessions", `{"corpus_id":"c_fixture001"}`, 201)
		if !workspace.ValidSessionID(sid) {
			t.Fatal("bad session ID")
		}
		return sid
	}
	run := func(sid string) string {
		rid := app.resourceID(t, "/api/v1/sessions/"+sid+"/runs", `{"prompt":"read fixture"}`, 202)
		if !workspace.ValidRunID(rid) {
			t.Fatal("bad run ID")
		}
		until := time.Now().Add(20 * time.Second)
		for time.Now().Before(until) {
			_, body := app.request(t, "GET", "/api/v1/runs/"+rid, "", 200)
			var snap struct{ Status string }
			if err := json.Unmarshal(body, &snap); err != nil {
				t.Fatal(err)
			}
			switch snap.Status {
			case "succeeded":
				return rid
			case "queued", "running":
				time.Sleep(25 * time.Millisecond)
			default:
				t.Fatalf("unexpected run status %q", snap.Status)
			}
		}
		t.Fatal("fixture run did not finish")
		return ""
	}
	streamSID := newSession()
	checkProcessStreamCancel(t, app, streamSID, blocked)
	unblock()
	otherSID, sid := newSession(), newSession()
	due, fresh := run(otherSID), run(sid)
	history := "/api/v1/sessions/" + sid + "/events"
	_, hidden := app.request(t, "GET", history+"?limit=1", "", 200)
	var first struct {
		Items []json.RawMessage
		Next  string `json:"next_seq"`
		More  bool   `json:"has_more"`
	}
	if json.Unmarshal(hidden, &first) != nil || first.Items == nil || len(first.Items) != 0 || first.Next != "1" || !first.More {
		t.Fatal("private initialization row did not advance history")
	}
	_, page := app.request(t, "GET", history+"?after_seq=1", "", 200)
	var events struct {
		Items []struct {
			Type  string
			RunID string `json:"run_id"`
		}
	}
	if json.Unmarshal(page, &events) != nil || len(events.Items) == 0 || events.Items[len(events.Items)-1].Type != "session/end" {
		t.Fatal("confirmed end missing from history")
	}
	seenTool := false
	for _, e := range events.Items {
		if e.RunID != fresh {
			t.Fatal("wrong historical run")
		}
		if e.Type == "tool/result" {
			seenTool = true
		}
	}
	if !seenTool || !bytes.Contains(page, []byte(`"finished"`)) || !bytes.Contains(page, []byte(`先检查 fixture 文件，再给出结果。`)) || !bytes.Contains(page, []byte(`"phase":"thinking"`)) || bytes.Contains(page, []byte("sample.txt")) || bytes.Contains(page, []byte("fixture output")) || bytes.Contains(page, []byte(`"arguments"`)) {
		t.Fatal("unsafe or incomplete history projection")
	}
	app.request(t, "GET", history+"?after_seq=9223372036854775807", "", 400)
	checkProcessStreamReplay(t, app, sid, page)
	list := "/api/v1/sessions/" + sid + "/runs"
	newer := run(sid)
	checkList := func(query, rid string) *string {
		t.Helper()
		_, b := app.request(t, "GET", list+query, "", 200)
		var page struct {
			Items []json.RawMessage `json:"items"`
			Next  *string           `json:"next_cursor"`
		}
		_, snap := app.request(t, "GET", "/api/v1/runs/"+rid, "", 200)
		if json.Unmarshal(b, &page) != nil || len(page.Items) != 1 || !bytes.Equal(page.Items[0], snap) || !bytes.Contains(snap, []byte(`"completeness":"partial"`)) {
			t.Fatal("run list differs from owned terminal snapshot with recorded usage")
		}
		return page.Next
	}
	next := checkList("?limit=1", newer)
	if next == nil || *next == "" {
		t.Fatal("missing resume cursor")
	}
	resume := "?cursor=" + url.QueryEscape(*next)
	app.request(t, "GET", "/api/v1/sessions/"+otherSID+"/runs"+resume, "", 400)
	path := func(rid string) string { return "/api/v1/runs/" + rid + "/artifacts/output_000001.txt" }
	check := func(rid string) {
		h, b := app.request(t, "GET", path(rid), "", 200)
		if !bytes.Equal(b, full) || h.Get("Content-Disposition") != `attachment; filename="output_000001.txt"` {
			t.Fatal("download did not match corpus bytes and attachment name")
		}
	}
	check(due)
	check(fresh)
	app.login(t, roots.State, 1)
	app.request(t, "GET", path(fresh), "", 404)
	app.request(t, "GET", history, "", 404)
	app.request(t, "GET", "/api/v1/sessions/"+sid+"/stream?after_seq=99", "", 404)
	app.request(t, "GET", list+resume, "", 404)
	app.stop(t)
	// Advance only one acknowledged sealed timestamp in this stopped test fixture;
	// do not sleep 24h, change the host clock or add a production expiry override.
	record := filepath.Join(traces, "_records", due+".json")
	before, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		State, RunID string
		SealedAt     time.Time
	}
	if err := json.Unmarshal(before, &saved); err != nil || saved.State != "sealed" || saved.RunID != due || saved.SealedAt.IsZero() {
		t.Fatal("unexpected sealed fixture")
	}
	previous, _ := json.Marshal(saved.SealedAt)
	past, _ := json.Marshal(saved.SealedAt.Add(-25 * time.Hour))
	if bytes.Count(before, previous) != 1 {
		t.Fatal("ambiguous fixture timestamp")
	}
	if err := os.WriteFile(record, bytes.Replace(before, previous, past, 1), 0600); err != nil {
		t.Fatal(err)
	}
	app = start()
	app.login(t, roots.State, 0)
	if checkList(resume, fresh) != nil {
		t.Fatal("list did not end after restart")
	}
	check(fresh)
	app.request(t, "GET", path(due), "", 404)
	for _, p := range []string{record, filepath.Join(traces, due)} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("startup did not reclaim expired fixture")
		}
	}
	// Fault injection only against our newly created, positively identified output.
	file := filepath.Join(traces, fresh, "files", "output_000001.txt")
	stored, err := os.ReadFile(file)
	if err != nil || !bytes.Equal(full, stored) {
		t.Fatal("not the expected fixture output")
	}
	if err := os.Chmod(file, 0644); err != nil {
		t.Fatal(err)
	}
	app.request(t, "GET", path(fresh), "", 500)
	app.waitLog(t, "故障驻留")
	origin, _ := url.Parse(app.origin)
	c, err := net.DialTimeout("tcp", origin.Host, time.Second)
	if err == nil {
		c.Close()
		t.Fatal("faulted process still listening")
	}
	if err := app.cmd.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatal("faulted process exited")
	}
	deployment := runtime["deployment_id"].(string)
	machine := runtime["machine_id"].(string)
	if p, err := scheduler.Acquire(roots.State, deployment, machine); err == nil {
		p.Close()
		t.Fatal("faulted process released permit")
	} else if !errors.Is(err, scheduler.ErrAlreadyRunning) {
		t.Fatal("unexpected permit probe result", err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatal("evidence lost")
	}
}

type outputProcess struct {
	cmd               *exec.Cmd
	log, origin, csrf string
	cookie            *http.Cookie
	done              chan struct{}
	err               error
	client            http.Client
}

var outputOrigin = regexp.MustCompile(`生命周期启动：(http://127\.0\.0\.1:[0-9]+)`)

func startOutputProcess(t *testing.T, bin, config, dir string) *outputProcess {
	t.Helper()
	f, err := os.CreateTemp(dir, "child-*.log")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-local-dev-auth", "-addr", "127.0.0.1:0", "-platform-config", config, "-max-tokens", "131072")
	cmd.Stdout, cmd.Stderr = f, f
	p := &outputProcess{cmd: cmd, log: f.Name(), done: make(chan struct{}), client: http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}}
	err = cmd.Start()
	closeErr := f.Close()
	if err != nil {
		t.Fatal(err)
	}
	go func() { p.err = cmd.Wait(); close(p.done) }()
	t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			_ = cmd.Process.Kill()
			<-p.done
		}
	})
	if closeErr != nil {
		t.Fatal(closeErr)
	}
	log := p.waitLog(t, "生命周期启动：")
	m := outputOrigin.FindStringSubmatch(log)
	if len(m) != 2 {
		t.Fatal("missing loopback origin")
	}
	p.origin = m[1]
	return p
}
func (p *outputProcess) waitLog(t *testing.T, marker string) string {
	t.Helper()
	until := time.Now().Add(15 * time.Second)
	for time.Now().Before(until) {
		b, err := os.ReadFile(p.log)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte(marker)) {
			return string(b)
		}
		select {
		case <-p.done:
			t.Fatalf("Web exited before %s (private log not printed)", marker)
		case <-time.After(25 * time.Millisecond):
		}
	}
	t.Fatalf("Web did not reach %s", marker)
	return ""
}
func (p *outputProcess) stop(t *testing.T) {
	t.Helper()
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.done:
		if p.err != nil {
			t.Fatal("graceful Web exit failed", p.err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Web did not stop")
	}
}
func (p *outputProcess) request(t *testing.T, method, path, body string, want int) (http.Header, []byte) {
	t.Helper()
	r, err := http.NewRequest(method, p.origin+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if p.cookie != nil {
		r.AddCookie(p.cookie)
	}
	r.Header.Set("Origin", p.origin)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-CSRF-Token", p.csrf)
	key, err := auth.RandomToken()
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Idempotency-Key", key)
	resp, err := p.client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	b, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	closeErr := resp.Body.Close()
	if resp.StatusCode != want || readErr != nil || closeErr != nil {
		t.Fatalf("%s %s status %d want %d (response withheld)", method, path, resp.StatusCode, want)
	}
	if path == "/auth/local/login" {
		cookies := resp.Cookies()
		if len(cookies) != 1 {
			t.Fatal("missing login cookie")
		}
		p.cookie = cookies[0]
	}
	return resp.Header, b
}
func (p *outputProcess) login(t *testing.T, state string, idx int) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(state, "local-login.json"))
	if err != nil {
		t.Fatal("cannot open fixture credentials")
	}
	var creds []struct {
		Token string `json:"login_token"`
	}
	if json.Unmarshal(raw, &creds) != nil || len(creds) != 2 {
		t.Fatal("unexpected fixture credentials")
	}
	body, _ := json.Marshal(map[string]string{"login_token": creds[idx].Token})
	_, reply := p.request(t, "POST", "/auth/local/login", string(body), 200)
	var res struct {
		Token string `json:"csrf_token"`
	}
	if json.Unmarshal(reply, &res) != nil || res.Token == "" {
		t.Fatal("missing CSRF token")
	}
	p.csrf = res.Token
}
func (p *outputProcess) resourceID(t *testing.T, path, body string, status int) string {
	t.Helper()
	_, b := p.request(t, "POST", path, body, status)
	var dto struct{ ID string }
	if err := json.Unmarshal(b, &dto); err != nil {
		t.Fatal(err)
	}
	return dto.ID
}
