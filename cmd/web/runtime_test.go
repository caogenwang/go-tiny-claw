package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/modelcall"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
)

type runtimeTestCloser struct {
	calls atomic.Int32
	fn    func() error
}

func (c *runtimeTestCloser) Close() error {
	c.calls.Add(1)
	if c.fn != nil {
		return c.fn()
	}
	return nil
}

type runtimeTestManager struct{ closer *runtimeTestCloser }

func (m runtimeTestManager) Join() error { return m.closer.Close() }

type runtimeTestWorker struct {
	done   chan struct{}
	once   sync.Once
	closer *runtimeTestCloser
}

func (w *runtimeTestWorker) Done() <-chan struct{} { return w.done }
func (w *runtimeTestWorker) stop()                 { w.once.Do(func() { close(w.done) }) }
func (w *runtimeTestWorker) Close() error          { w.stop(); return w.closer.Close() }

func runtimeFixture(t *testing.T) (*webRuntime, *runtimeTestWorker, *runtimeTestCloser, *runtimeTestCloser) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	pool, permit := &runtimeTestCloser{}, &runtimeTestCloser{}
	worker := &runtimeTestWorker{done: make(chan struct{}), closer: &runtimeTestCloser{}}
	r := &webRuntime{ctx: ctx, cancel: cancel, worker: worker, pool: pool, permit: permit, accepting: true}
	t.Cleanup(cancel)
	return r, worker, pool, permit
}

func waitRuntimeSignal(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal("lifecycle barrier not reached")
	}
}

func TestWebLifecycleJoinsHandlersBeforeWorkerAndAuthority(t *testing.T) {
	r, worker, pool, permit := runtimeFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	worker.closer.fn = func() error { close(entered); <-release; return nil }
	if !r.BeginHTTP() {
		t.Fatal("HTTP admission failed")
	}
	finished := make(chan error, 1)
	go func() { finished <- r.Close(nil) }()
	waitRuntimeSignal(t, r.Done())
	if r.BeginHTTP() {
		r.EndHTTP()
		t.Fatal("new handler entered after stop")
	}
	select {
	case <-entered:
		t.Fatal("worker join bypassed live handler")
	default:
	}
	if pool.calls.Load() != 0 || permit.calls.Load() != 0 {
		t.Fatal("authority released before handlers")
	}
	r.EndHTTP()
	waitRuntimeSignal(t, entered)
	if pool.calls.Load() != 0 || permit.calls.Load() != 0 {
		t.Fatal("authority released before worker ACK")
	}
	close(release)
	if err := <-finished; err != nil {
		t.Fatal("clean join failed")
	}
	if r.retained || pool.calls.Load() != 1 || permit.calls.Load() != 1 {
		t.Fatal("clean shutdown did not release once")
	}
	if err := r.Close(nil); err != nil || worker.closer.calls.Load() != 1 || pool.calls.Load() != 1 || permit.calls.Load() != 1 {
		t.Fatal("repeated Close retried cleanup")
	}
}

func TestWebLifecycleJoinsNotificationListenerBeforePool(t *testing.T) {
	r, _, pool, permit := runtimeFixture(t)
	r.replayListenerDone = make(chan struct{})
	finished := make(chan error, 1)
	go func() { finished <- r.Close(nil) }()
	waitRuntimeSignal(t, r.Done())
	if pool.calls.Load() != 0 || permit.calls.Load() != 0 {
		t.Fatal("released authority while listener is stopping")
	}
	close(r.replayListenerDone)
	if err := <-finished; err != nil || pool.calls.Load() != 1 || permit.calls.Load() != 1 {
		t.Fatal("did not release on join", err)
	}
}

func TestWebLifecycleClosesResourcesInOwnershipOrder(t *testing.T) {
	r, worker, pool, permit := runtimeFixture(t)
	var order []string
	record := func(name string) func() error { return func() error { order = append(order, name); return nil } }
	worker.closer.fn = record("worker")
	r.execution = &runtimeTestCloser{fn: func() error { t.Error("bound executor closed outside worker"); return nil }}
	r.trace = &runtimeTestCloser{fn: record("trace")}
	r.manager = runtimeTestManager{&runtimeTestCloser{fn: record("manager")}}
	pool.fn, permit.fn = record("pool"), record("permit")
	if err := r.Close(nil); err != nil {
		t.Fatal("ordered close failed")
	}
	want := []string{"worker", "trace", "manager", "pool", "permit"}
	if len(order) != len(want) {
		t.Fatal("missing resource close")
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatal("ownership close order changed")
		}
	}
}

func TestWebStartupOperationJoinsAndRejectsLateACK(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- webStartupOperation(ctx, func(context.Context) error { close(entered); <-release; return nil })
	}()
	waitRuntimeSignal(t, entered)
	cancel()
	select {
	case <-done:
		close(release)
		t.Fatal("cancellation abandoned startup operation")
	default:
	}
	close(release)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal("late startup ACK accepted")
	}
}

func TestWebLifecycleFaultsRetainRealPermitWithoutRetry(t *testing.T) {
	for _, mode := range []string{"worker", "trace", "manager", "lease", "http", "pool"} {
		t.Run(mode, func(t *testing.T) {
			r, worker, pool, _ := runtimeFixture(t)
			state := filepath.Join(t.TempDir(), "state")
			if err := os.Mkdir(state, 0700); err != nil {
				t.Fatal(err)
			}
			permit, err := scheduler.Acquire(state, "runtime_test", "machine_test")
			if err != nil {
				t.Fatal("test permit unavailable")
			}
			defer permit.Close() // Only test-owned, actually stopped fake resources.
			r.permit = permit
			fault := errors.New("synthetic lifecycle fault")
			var prior error
			switch mode {
			case "worker":
				worker.closer.fn = func() error { return fault }
			case "trace":
				r.trace = &runtimeTestCloser{fn: func() error { return fault }}
			case "manager":
				r.manager = runtimeTestManager{&runtimeTestCloser{fn: func() error { return fault }}}
			case "http":
				prior = fault
			case "pool":
				pool.fn = func() error { return fault }
			case "lease":
				slots, err := scheduler.NewCallSlots(scheduler.CallSlotLimits{Global: 1, PerTenant: 1, WaitTimeout: time.Second})
				if err != nil {
					t.Fatal(err)
				}
				r.slots = slots
				lease, err := slots.Acquire(context.Background(), "tenant_test")
				if err != nil {
					t.Fatal(err)
				}
				defer lease.Close() // Do not let lifecycle release an unknown lease.
			}
			first := r.Close(prior)
			if !errors.Is(first, errWebClosureUnconfirmed) || !r.retained {
				t.Fatal("uncertainty lost")
			}
			second, err := scheduler.Acquire(state, "runtime_test", "machine_test")
			if second != nil {
				second.Close()
				t.Fatal("fault released the real permit")
			}
			if !errors.Is(err, scheduler.ErrAlreadyRunning) {
				t.Fatal("permit exclusion was not preserved")
			}
			wantPool := int32(0)
			if mode == "pool" {
				wantPool = 1
			}
			if pool.calls.Load() != wantPool {
				t.Fatal("pool closed before confirmation")
			}
			if r.Close(nil) != first || worker.closer.calls.Load() != 1 || pool.calls.Load() != wantPool {
				t.Fatal("fault was cleared or cleanup retried")
			}
		})
	}
}

type runtimeObservedListener struct {
	net.Listener
	closed chan struct{}
	once   sync.Once
}

func (l *runtimeObservedListener) Close() error {
	err := l.Listener.Close()
	l.once.Do(func() { close(l.closed) })
	return err
}

func TestWebLifecycleWorkerDoneStopsSocketBeforeActualJoin(t *testing.T) {
	r, worker, pool, permit := runtimeFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	worker.closer.fn = func() error { close(entered); <-release; return errors.New("synthetic worker fault") }
	r.watchWorker()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	observed := &runtimeObservedListener{Listener: listener, closed: make(chan struct{})}
	platform := &webPlatform{lifecycle: r}
	server := newHTTPServer(listener.Addr().String(), platform)
	result := make(chan error, 1)
	go func() { result <- runWebServer(context.Background(), server, observed, platform) }()
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://" + listener.Addr().String() + "/")
	if err != nil {
		t.Fatal("local socket did not serve")
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatal("unexpected migration page status")
	}
	worker.stop()
	waitRuntimeSignal(t, r.Done())
	waitRuntimeSignal(t, observed.closed)
	waitRuntimeSignal(t, entered)
	if pool.calls.Load() != 0 || permit.calls.Load() != 0 {
		t.Fatal("Done was used as join ACK")
	}
	select {
	case <-result:
		t.Fatal("server returned before worker joined")
	default:
	}
	if r.BeginHTTP() {
		r.EndHTTP()
		t.Fatal("HTTP admission reopened")
	}
	close(release)
	if err := <-result; !errors.Is(err, errWebClosureUnconfirmed) || !r.retained {
		t.Fatal("worker fault did not retain authority")
	}
}

func TestWebLifecycleGateKeeps503AndLegacyClosed(t *testing.T) {
	r, worker, _, _ := runtimeFixture(t)
	platform := &webPlatform{lifecycle: r}
	rec := httptest.NewRecorder()
	platform.ServeHTTP(rec, httptest.NewRequest("GET", "/api/message", nil))
	assertAPIError(t, rec, 404)
	worker.stop() // Deliberately do not start watcher: no admission race window.
	for _, route := range []string{"/", "/api/v1/sessions", "/auth/local/login"} {
		rec = httptest.NewRecorder()
		platform.ServeHTTP(rec, httptest.NewRequest("GET", route, nil))
		assertAPIError(t, rec, 503)
	}
	if err := r.Close(nil); err != nil {
		t.Fatal("clean synthetic close failed")
	}
}

func runtimeConfigFixture() *webRuntimeConfig {
	return &webRuntimeConfig{DeploymentID: "runtime_test", MachineID: "machine_test", DSNFile: "/not-read/connection", Schema: "claw", TraceRoot: "/not-opened/traces",
		Concurrency: 2, PerTenantExecutors: 1, GlobalCalls: 2, PerTenantCalls: 1,
		MaxCallWaiters: 2, PerTenantWaiters: 1, CallWaitSeconds: 1, MaxCalls: 4,
		QueueLimits: webQueueLimits{Global: 8, PerTenant: 4, PerUser: 2, PerSession: 1},
		Model: webModelConfig{BaseURL: "http://127.0.0.1:1/v1", Name: "synthetic-local-model", BoundsVerified: true,
			InputTokenCeiling: 64, OutputLimit: 16, TimeoutSeconds: 1, MaxRequestBytes: 65536, MaxResponseBytes: 65536}}
}

func TestWebRuntimeExecutorConfigBindsBothProvidersWithoutEnablingCompaction(t *testing.T) {
	c := runtimeConfigFixture()
	c.Thinking = true
	c.SessionTokenCeiling = 4096
	backend, err := modelcall.NewOpenAIBackend(c.Model.backendConfig("")) // Local validation only; no request.
	if err != nil {
		t.Fatal("synthetic backend configuration failed")
	}
	cfg := c.executorConfig(backend, 7, 128, 3*time.Second)
	if cfg.Summary == nil || cfg.Main.Backend != backend || cfg.Summary.Backend != backend ||
		cfg.Main.OutputLimit != c.Model.OutputLimit || cfg.Summary.OutputLimit != cfg.Main.OutputLimit ||
		cfg.Main.Timeout != time.Duration(c.Model.TimeoutSeconds)*time.Second || cfg.Summary.Timeout != cfg.Main.Timeout {
		t.Fatal("runtime bypassed fixed bounded main/summary configuration")
	}
	if cfg.MaxExecutors != c.Concurrency || cfg.TokenAllowance != 128 || cfg.SessionTokenCeiling != 4096 ||
		cfg.MaxCalls != c.MaxCalls || cfg.MaxTurns != 7 || cfg.MaxDuration != 3*time.Second || !cfg.Thinking ||
		cfg.PollInterval != 200*time.Millisecond || cfg.OperationTimeout != 5*time.Second {
		t.Fatal("runtime lost finite execution limits")
	}
	if cfg.Compact.TriggerTokens != 0 || cfg.Compact.RetainTurns != 0 {
		t.Fatal("summary wiring silently enabled compaction")
	}
	// Config owns its spec rather than retaining a mutable administrator config.
	wantLimit := c.Model.OutputLimit
	c.Model.OutputLimit++
	if cfg.Main.OutputLimit != wantLimit || cfg.Summary.OutputLimit != wantLimit {
		t.Fatal("runtime model limits changed after assembly")
	}
}

func TestWebRuntimeRejectsInvalidOrCanceledBootBeforeIO(t *testing.T) {
	for _, mode := range []string{"missing", "unverified", "remote_no_key", "concurrency", "duration", "turns", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			cfg := platformConfig{Runtime: runtimeConfigFixture()}
			ctx := context.Background()
			turns, duration := 2, time.Second
			switch mode {
			case "missing":
				cfg.Runtime = nil
			case "unverified":
				cfg.Runtime.Model.BoundsVerified = false
			case "remote_no_key":
				cfg.Runtime.Model.BaseURL = "https://example.invalid/v1"
			case "concurrency":
				cfg.Runtime.PerTenantExecutors = 3
			case "duration":
				duration = 11 * time.Minute
			case "turns":
				turns = 10001
			case "canceled":
				c, cancel := context.WithCancel(ctx)
				cancel()
				ctx = c
			}
			r, err := bootWebRuntime(ctx, cfg, turns, 128, duration)
			if r != nil || !errors.Is(err, errWebRuntimeConfig) {
				t.Fatal("invalid startup reached resource acquisition")
			}
		})
	}
}

func TestWebRuntimePrivateKeyRejectsReadableAliasesAndUnsafeFiles(t *testing.T) {
	base := t.TempDir()
	roots := workspace.Roots{Corpora: filepath.Join(base, "corpora"), Workspaces: filepath.Join(base, "workspaces"), State: filepath.Join(base, "state")}
	trace := filepath.Join(base, "traces")
	for _, dir := range []string{roots.Corpora, roots.Workspaces, roots.State, trace} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	name := filepath.Join(roots.State, "synthetic-key")
	if err := os.WriteFile(name, []byte("synthetic-not-a-real-key\n"), 0600); err != nil {
		t.Fatal(err)
	}
	key, err := readWebAPIKey(name, roots, trace)
	if err != nil || key != "synthetic-not-a-real-key" {
		t.Fatal("private synthetic key failed")
	}
	readable := filepath.Join(roots.Workspaces, "nested")
	if err := os.Mkdir(readable, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(readable, "synthetic-key"), []byte("synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(readable, alias); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(readable, "synthetic-key"), filepath.Join(alias, "synthetic-key")} {
		if got, err := readWebAPIKey(path, roots, trace); got != "" || err == nil {
			t.Fatal("readable-root alias accepted")
		}
	}
	link := filepath.Join(roots.State, "key-link")
	if err := os.Symlink(name, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readWebAPIKey(link, roots, trace); err == nil {
		t.Fatal("key symlink accepted")
	}
	if err := os.Chmod(name, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readWebAPIKey(name, roots, trace); err == nil {
		t.Fatal("public key file accepted")
	}
	if err := os.Chmod(name, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(name, filepath.Join(roots.State, "key-hardlink")); err != nil {
		t.Fatal(err)
	}
	if _, err := readWebAPIKey(name, roots, trace); err == nil {
		t.Fatal("multiple hard links accepted")
	}
}
