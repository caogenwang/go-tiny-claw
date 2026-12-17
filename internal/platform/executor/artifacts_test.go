package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/observability"
	"github.com/caogenwang/go-tiny-claw/internal/platform/modelcall"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// Actual private allocator/workspace/reader, with an explicitly synthetic DB
// authorization source and repository. Not an application/PG restart fixture.
func allocatedAuthorizationFixture(t *testing.T, text string, edit func(*workspace.TraceLimits)) (Authorize, *workspace.TraceAllocator, *authorizationReaderFixture, *workspace.Manager, *workspace.Catalog, storage.ClaimedRun, string) {
	t.Helper()
	_, reader, manager, catalog, claim, legacy := workspaceAuthorizationFixtureWithText(t, true, text)
	root := filepath.Join(filepath.Dir(legacy), "allocated-traces")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	limits := workspace.DefaultTraceLimits()
	if edit != nil {
		edit(&limits)
	}
	allocator, err := workspace.NewTraceAllocator(manager, root, limits)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { allocator.Close() })
	authorize, err := NewWorkspaceAuthorizerWithArtifacts(reader, manager, claim.Model, allocator)
	if err != nil {
		t.Fatal(err)
	}
	return authorize, allocator, reader, manager, catalog, claim, root
}

func setArtifactClaim(t *testing.T, repo *repoFixture, claim storage.ClaimedRun) {
	t.Helper()
	repo.claim = claim
	raw, err := json.Marshal(session.SessionStart{ID: claim.SessionID, WorkDir: claim.WorkDir, Model: claim.Model, FormatVersion: session.FormatVersion})
	if err != nil {
		t.Fatal(err)
	}
	repo.store.events[0].Data = raw
}

func noWorkspaceArtifacts(t *testing.T, claim storage.ClaimedRun) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(claim.WorkDir, ".claw")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("default workspace trace/spill created", err)
	}
}

func assertArtifactState(t *testing.T, root, rid, state string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "_records", rid+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var record struct{ State string }
	if err := json.Unmarshal(raw, &record); err != nil || record.State != state {
		t.Fatal("wrong retained artifact state", record.State, err)
	}
}

type artifactWriterFixture struct {
	allocator *workspace.TraceAllocator
	write     func(context.Context, workspace.TraceAllocation, string, []byte) error
	seal      func(context.Context, workspace.TraceAllocation) error
	writes    atomic.Int32
	seals     atomic.Int32
}

func (f *artifactWriterFixture) Write(ctx context.Context, a workspace.TraceAllocation, name string, data []byte) error {
	f.writes.Add(1)
	if f.write != nil {
		return f.write(ctx, a, name, data)
	}
	return f.allocator.Write(ctx, a, name, data)
}
func (f *artifactWriterFixture) Seal(ctx context.Context, a workspace.TraceAllocation) error {
	f.seals.Add(1)
	if f.seal != nil {
		return f.seal(ctx, a)
	}
	return f.allocator.Seal(ctx, a)
}

func confinedReadBackend(b *backendFixture, check func([]schema.Message)) {
	b.attempt = func(ctx context.Context, messages []schema.Message, defs []schema.ToolDefinition, _ int) (modelcall.Reply, error) {
		if len(defs) != 1 || defs[0].Name != "read_file" {
			return modelcall.Reply{ResourcesClosed: true}, errors.New("unexpected tool capability")
		}
		message := &schema.Message{Role: schema.RoleAssistant, Usage: &schema.Usage{}}
		if b.calls.Load() == 1 {
			message.ToolCalls = []schema.ToolCall{{ID: "fixture_large_read", Name: "read_file", Arguments: json.RawMessage(`{"path":"safe.txt"}`)}}
		} else {
			if check != nil {
				check(messages)
			}
			message.Content = "fixture done"
		}
		return modelcall.Reply{ResourcesClosed: true, UsageComplete: true, Message: message}, ctx.Err()
	}
}

func TestAllocatedAuthorizerChecksCurrentAuthorityBeforePrepareAndNeverReuses(t *testing.T) {
	for _, mode := range []string{"grant_denied", "DB_error", "late_source", "success"} {
		t.Run(mode, func(t *testing.T) {
			authorize, allocator, reader, _, catalog, claim, root := allocatedAuthorizationFixture(t, "fixture", nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			sentinel := errors.New("synthetic authority failure")
			switch mode {
			case "grant_denied":
				if err := catalog.SetReaders(reader.source.Journal.CorpusID, nil); err != nil {
					t.Fatal(err)
				}
			case "DB_error":
				reader.err = sentinel
			case "late_source":
				reader.after = cancel
			}
			env, err := authorize(ctx, claim)
			if mode != "success" {
				if err == nil || env.Artifacts != nil || env.Business.Tools != nil {
					t.Fatal("authority rejection allocated execution resources", err)
				}
				if _, err := os.Lstat(filepath.Join(root, claim.Binding.RunID)); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("unauthorized allocation exists", err)
				}
				if mode == "DB_error" && !errors.Is(err, ErrAuthorizationUnconfirmed) {
					t.Fatal("authority error became absence", err)
				}
				return
			}
			if err != nil || env.Artifacts == nil || env.TraceDir != "" || env.Business.EnableSubagent {
				t.Fatal("allocator not selected", err)
			}
			allocation, err := allocator.Lookup(t.Context(), claim.Owner, claim.SessionID, claim.Binding.RunID)
			if err != nil || allocation != env.Artifacts.allocation || allocation.Directory != filepath.Join(root, claim.Binding.RunID, "files") {
				t.Fatal("capability not bound to owner/session/run", err)
			}
			if next, err := authorize(t.Context(), claim); !errors.Is(err, ErrArtifactsUnconfirmed) || next.Artifacts != nil || reader.calls.Load() != 2 {
				t.Fatal("retained allocation reused or authorization cached", err)
			}
			assertArtifactState(t, root, claim.Binding.RunID, "ready")
			noWorkspaceArtifacts(t, claim)
		})
	}
}

func TestExecutorAllocationQuotaRejectsBeforeModelAndStoreWithoutRefund(t *testing.T) {
	authorize, allocator, _, _, _, claim, root := allocatedAuthorizationFixture(t, "fixture", func(limits *workspace.TraceLimits) {
		limits.MaxRuns, limits.MaxTenantRuns = 1, 1
	})
	first, err := authorize(t.Context(), claim)
	if err != nil {
		t.Fatal(err)
	}
	retained := claim.Binding.RunID
	claim.Binding.RunID = "r_fixture002"
	b := &backendFixture{}
	e, repo, _ := executorFixture(t, b, nil)
	setArtifactClaim(t, repo, claim)
	e.authorize = authorize
	out, err := e.Execute(t.Context(), claim)
	if !errors.Is(err, workspace.ErrQuota) || out.StopService || out.Snapshot.Status != run.Interrupted || repo.finals.Load() != 1 || repo.opens.Load() != 0 || b.calls.Load() != 0 {
		t.Fatal("pre-I/O quota rejection started execution or stopped whole service", err)
	}
	allocation, err := allocator.Lookup(t.Context(), claim.Owner, claim.SessionID, retained)
	if err != nil || allocation != first.Artifacts.allocation {
		t.Fatal("existing reservation lost", err)
	}
	assertArtifactState(t, root, retained, "ready")
	if _, err := os.Stat(filepath.Join(root, claim.Binding.RunID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("quota rejection created directory", err)
	}
	noWorkspaceArtifacts(t, claim)
}

func TestExecutorUnconfirmedOrClosedAllocatorStopsBeforeModelAndStore(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(map[bool]string{false: "owner_marker_changed", true: "allocator_closed"}[closed], func(t *testing.T) {
			authorize, allocator, _, _, _, claim, root := allocatedAuthorizationFixture(t, "fixture", nil)
			if closed {
				if err := allocator.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				// Alter only this fixture's freshly-created marker, never a user root.
				if err := os.WriteFile(filepath.Join(root, ".trace-owner"), []byte("synthetic invalid owner"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			b := &backendFixture{}
			e, repo, _ := executorFixture(t, b, nil)
			setArtifactClaim(t, repo, claim)
			e.authorize = authorize
			out, err := e.Execute(t.Context(), claim)
			if !errors.Is(err, ErrArtifactsUnconfirmed) || !out.StopService || repo.finals.Load() != 0 || repo.opens.Load() != 0 || b.calls.Load() != 0 || !e.isStopped() {
				t.Fatal("unknown/closed allocator became absent directory or task success", err)
			}
			if _, err := os.Lstat(filepath.Join(root, claim.Binding.RunID)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("failed authority created allocation", err)
			}
			noWorkspaceArtifacts(t, claim)
		})
	}
}

func TestAllocatedAuthorizerConfigurationRejectsBeforeSourceIO(t *testing.T) {
	_, allocator, reader, manager, _, claim, _ := allocatedAuthorizationFixture(t, "fixture", nil)
	for _, tc := range []struct {
		source    AuthorizationReader
		manager   *workspace.Manager
		model     string
		allocator *workspace.TraceAllocator
	}{
		{nil, manager, claim.Model, allocator}, {reader, nil, claim.Model, allocator},
		{reader, manager, "", allocator}, {reader, manager, claim.Model, nil},
	} {
		if _, err := NewWorkspaceAuthorizerWithArtifacts(tc.source, tc.manager, tc.model, tc.allocator); !errors.Is(err, ErrConfig) {
			t.Fatal(err)
		}
	}
	if reader.calls.Load() != 0 {
		t.Fatal("invalid configuration reached authority source")
	}
}

func TestExecutorAllocatedOutputsUseConfinedReadAndOnlyCurrentRunTrace(t *testing.T) {
	full := strings.Repeat("大输出\n", 2000)
	authorize, allocator, _, _, _, claim, root := allocatedAuthorizationFixture(t, full, nil)
	b := &backendFixture{}
	confinedReadBackend(b, func(messages []schema.Message) {
		found := false
		for _, message := range messages {
			if message.ToolCallID == "fixture_large_read" {
				found = true
				if !strings.Contains(message.Content, "artifact:"+claim.Binding.RunID+"/output_000001.txt") || strings.Contains(message.Content, root) || len(message.Content) > 9024 {
					t.Error("wrong recorded preview/reference")
				}
			}
		}
		if !found {
			t.Error("output reference absent from derived model history")
		}
	})
	e, repo, slots := executorFixture(t, b, nil)
	setArtifactClaim(t, repo, claim)
	e.authorize = authorize
	out, err := e.Execute(t.Context(), claim)
	if err != nil || out.StopService || out.Snapshot.Status != run.Succeeded || repo.finals.Load() != 1 || b.calls.Load() != 2 || slots.State().Active != 0 {
		t.Fatal("allocated execution not completed", out, err)
	}
	allocation, err := allocator.Lookup(t.Context(), claim.Owner, claim.SessionID, claim.Binding.RunID)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(allocation.Directory, "output_000001.txt"))
	if err != nil || string(data) != full {
		t.Fatal("full output missing", err)
	}
	data, err = os.ReadFile(filepath.Join(allocation.Directory, "trace.json"))
	if err != nil {
		t.Fatal(err)
	}
	var trace traceArtifact
	prefix, closed := repo.store.prefix()
	state, err := session.DeriveTaskState(prefix)
	if err != nil || state.RunID != claim.Binding.RunID || state.Checkpoint == nil || len(state.Operations) != 1 || state.Operations[0].ArtifactRef != "artifact:"+claim.Binding.RunID+"/output_000001.txt" {
		t.Fatal("missing committed artifact evidence", state, err)
	}
	name := strings.TrimPrefix(state.Operations[0].ArtifactRef, "artifact:"+state.RunID+"/")
	if raw, err := allocator.ReadOutput(t.Context(), claim.Owner, claim.SessionID, state.RunID, name); err != nil || string(raw) != full {
		t.Fatal("recovered artifact unreadable", err)
	}
	if err := json.Unmarshal(data, &trace); err != nil || !closed || trace.Scope != "run_event_interval" || trace.RunID != claim.Binding.RunID || trace.SessionID != claim.SessionID || trace.BeforeSeq != repo.before || trace.StartSeq != repo.before+1 || trace.EndSeq != int64(len(prefix)) {
		t.Fatal("trace interval is not the confirmed current run", err)
	}
	if len(trace.Span.Runs) != 1 || trace.Span.Runs[0].ID != claim.Binding.RunID || trace.Span.Runs[0].Turns != 2 {
		t.Fatal("unexpected trace scope", trace.Span.Runs)
	}
	got, _ := json.Marshal(trace.Span)
	want, _ := json.Marshal(observability.DeriveTrace(prefix[int(repo.before):]))
	if !bytes.Equal(got, want) || len(trace.Span.Children) != 2 || trace.Span.Children[0].Name != "Turn-2" {
		t.Fatal("trace counted old run or failed to reuse event derivation")
	}
	if bytes.Contains(data, []byte(allocation.Token)) || bytes.Contains(data, []byte(claim.WorkDir)) {
		t.Fatal("trace serialized private capability or whole-session metadata")
	}
	if err := allocator.Write(t.Context(), allocation, "after.txt", []byte("late")); !errors.Is(err, workspace.ErrBusy) {
		t.Fatal("completed allocation still writable", err)
	}
	assertArtifactState(t, root, claim.Binding.RunID, "sealed")
	noWorkspaceArtifacts(t, claim)
}

func TestExecutorArtifactWriteFaultsStopFutureModelCallsAndPreserveOwnership(t *testing.T) {
	for _, mode := range []string{"byte_quota", "file_quota", "write_error", "late_ACK"} {
		t.Run(mode, func(t *testing.T) {
			authorize, allocator, _, _, _, claim, root := allocatedAuthorizationFixture(t, strings.Repeat("x", 12000), func(limits *workspace.TraceLimits) {
				if mode == "byte_quota" {
					limits.MaxRunBytes = 512
				}
				if mode == "file_quota" {
					limits.MaxFiles = 1
				}
			})
			b := &backendFixture{}
			confinedReadBackend(b, nil)
			e, repo, slots := executorFixture(t, b, func(c *Config) { c.OperationTimeout = time.Second })
			setArtifactClaim(t, repo, claim)
			writer := &artifactWriterFixture{allocator: allocator}
			if mode == "write_error" {
				writer.write = func(context.Context, workspace.TraceAllocation, string, []byte) error {
					return errors.New("synthetic-private-write-error")
				}
			}
			if mode == "late_ACK" {
				writer.write = func(ctx context.Context, _ workspace.TraceAllocation, _ string, _ []byte) error {
					<-ctx.Done()
					return nil
				}
			}
			var artifact *Artifacts
			e.authorize = func(ctx context.Context, c storage.ClaimedRun) (Environment, error) {
				env, err := authorize(ctx, c)
				artifact = env.Artifacts
				if artifact != nil {
					artifact.writer = writer
				}
				return env, err
			}
			out, err := e.Execute(t.Context(), claim)
			wantCalls := int32(1)
			if mode == "file_quota" {
				wantCalls = 2
			}
			if !errors.Is(err, ErrArtifactsUnconfirmed) || !out.StopService || out.Evidence.CloseConfirmed || repo.finals.Load() != 0 || !e.isStopped() || b.calls.Load() != wantCalls || slots.State().Active != 0 || artifact == nil || artifact.err() == nil || writer.seals.Load() != 0 {
				t.Fatal("write fault became success/retry/terminal ACK", err, b.calls.Load(), repo.finals.Load())
			}
			assertArtifactState(t, root, claim.Binding.RunID, "ready")
			noWorkspaceArtifacts(t, claim)
			prefix, _ := repo.store.prefix()
			for _, ev := range prefix {
				if bytes.Contains(ev.Data, []byte("synthetic-private-write-error")) {
					t.Fatal("raw storage error exposed to model history")
				}
			}
		})
	}
}

func TestExecutorArtifactSealFailureAndLateACKCannotFinalize(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(map[bool]string{false: "error", true: "late_ACK"}[late], func(t *testing.T) {
			authorize, allocator, _, _, _, claim, root := allocatedAuthorizationFixture(t, "fixture", nil)
			e, repo, _ := executorFixture(t, &backendFixture{}, func(c *Config) { c.OperationTimeout = time.Second })
			setArtifactClaim(t, repo, claim)
			writer := &artifactWriterFixture{allocator: allocator}
			writer.seal = func(ctx context.Context, _ workspace.TraceAllocation) error {
				if _, closed := repo.store.prefix(); !closed || repo.finals.Load() != 0 {
					return errors.New("seal preceded close or followed terminal ACK")
				}
				if late {
					<-ctx.Done()
					return nil
				}
				return errors.New("synthetic seal failure")
			}
			e.authorize = func(ctx context.Context, c storage.ClaimedRun) (Environment, error) {
				env, err := authorize(ctx, c)
				if env.Artifacts != nil {
					env.Artifacts.writer = writer
				}
				return env, err
			}
			out, err := e.Execute(t.Context(), claim)
			if !errors.Is(err, ErrArtifactsUnconfirmed) || !out.StopService || out.Evidence.CloseConfirmed || repo.finals.Load() != 0 || writer.seals.Load() != 1 || writer.writes.Load() != 1 {
				t.Fatal("unconfirmed seal finalized or retried", err)
			}
			assertArtifactState(t, root, claim.Binding.RunID, "ready")
			noWorkspaceArtifacts(t, claim)
		})
	}
}

func TestExecutorArtifactCloseJoinsStoreThenActualSeal(t *testing.T) {
	authorize, allocator, _, _, _, claim, root := allocatedAuthorizationFixture(t, "fixture", nil)
	e, repo, slots := executorFixture(t, &backendFixture{}, nil)
	setArtifactClaim(t, repo, claim)
	storeEntered, storeRelease := make(chan struct{}), make(chan struct{})
	sealEntered, sealRelease := make(chan struct{}), make(chan struct{})
	var storeOnce, sealOnce sync.Once
	releaseStore := func() { storeOnce.Do(func() { close(storeRelease) }) }
	releaseSeal := func() { sealOnce.Do(func() { close(sealRelease) }) }
	defer releaseStore()
	defer releaseSeal()
	repo.store.closeStarted, repo.store.closeRelease = storeEntered, storeRelease
	writer := &artifactWriterFixture{allocator: allocator}
	writer.seal = func(ctx context.Context, a workspace.TraceAllocation) error {
		if _, closed := repo.store.prefix(); !closed || slots.State().Active != 0 {
			return errors.New("seal raced actual resource close")
		}
		close(sealEntered)
		<-sealRelease
		return allocator.Seal(ctx, a)
	}
	e.authorize = func(ctx context.Context, c storage.ClaimedRun) (Environment, error) {
		env, err := authorize(ctx, c)
		if env.Artifacts != nil {
			env.Artifacts.writer = writer
		}
		return env, err
	}
	results := make(chan resultFixture, 1)
	go func() { out, err := e.Execute(t.Context(), claim); results <- resultFixture{out, err} }()
	waitFixture(t, storeEntered)
	if writer.seals.Load() != 0 || repo.finals.Load() != 0 {
		t.Fatal("sealed before actual Store close")
	}
	assertArtifactState(t, root, claim.Binding.RunID, "ready")
	releaseStore()
	waitFixture(t, sealEntered)
	closeResult := make(chan error, 1)
	go func() { closeResult <- e.Close() }()
	waitFixture(t, e.Done())
	select {
	case <-closeResult:
		t.Fatal("Close escaped active seal")
	default:
	}
	select {
	case <-results:
		t.Fatal("Execute escaped active seal")
	default:
	}
	if repo.finals.Load() != 0 {
		t.Fatal("terminal ACK preceded actual seal")
	}
	releaseSeal()
	out := <-results
	if !out.out.StopService || !out.out.Evidence.CloseConfirmed || repo.finals.Load() != 0 {
		t.Fatal("shutdown invented terminal ACK or lost confirmed cleanup", out.err)
	}
	if err := <-closeResult; err != nil {
		t.Fatal("normal shutdown created storage fault", err)
	}
	assertArtifactState(t, root, claim.Binding.RunID, "sealed")
	noWorkspaceArtifacts(t, claim)
}

func TestExecutorUnconfirmedStoreCloseKeepsArtifactReadyWithoutSeal(t *testing.T) {
	authorize, allocator, _, _, _, claim, root := allocatedAuthorizationFixture(t, "fixture", nil)
	e, repo, _ := executorFixture(t, &backendFixture{}, nil)
	setArtifactClaim(t, repo, claim)
	repo.store.closeErr = errors.New("synthetic actual close failure")
	writer := &artifactWriterFixture{allocator: allocator}
	e.authorize = func(ctx context.Context, c storage.ClaimedRun) (Environment, error) {
		env, err := authorize(ctx, c)
		if env.Artifacts != nil {
			env.Artifacts.writer = writer
		}
		return env, err
	}
	out, err := e.Execute(t.Context(), claim)
	if err == nil || !out.StopService || out.Evidence.CloseConfirmed || repo.finals.Load() != 0 || writer.seals.Load() != 0 || writer.writes.Load() != 1 {
		t.Fatal("unconfirmed Store close sealed allocation", err)
	}
	assertArtifactState(t, root, claim.Binding.RunID, "ready")
	noWorkspaceArtifacts(t, claim)
}

func TestExecutorOwnsLateOrErrorArtifactRepliesButNeverForeignOrReused(t *testing.T) {
	for _, mode := range []string{"late_success", "error_with_resource", "foreign", "reused", "faulted_before_bind", "conflicting_directory"} {
		t.Run(mode, func(t *testing.T) {
			authorize, allocator, _, _, _, claim, root := allocatedAuthorizationFixture(t, "fixture", nil)
			b := &backendFixture{}
			e, repo, _ := executorFixture(t, b, func(c *Config) { c.OperationTimeout = time.Second })
			setArtifactClaim(t, repo, claim)
			writer := &artifactWriterFixture{allocator: allocator}
			e.authorize = func(ctx context.Context, c storage.ClaimedRun) (Environment, error) {
				env, err := authorize(ctx, c)
				if err != nil {
					return env, err
				}
				env.Artifacts.writer = writer
				switch mode {
				case "late_success":
					<-ctx.Done()
				case "error_with_resource":
					return env, errors.New("synthetic authorization reply failure")
				case "foreign":
					env.Artifacts.allocation.RunID = "r_foreign001"
				case "reused":
					if err := env.Artifacts.bind(c, e.config.OperationTimeout, e.stop); err != nil {
						return env, err
					}
				case "faulted_before_bind":
					// A pre-binding fault must not become a usable resource or be sealed.
					env.Artifacts.fail(errors.New("synthetic pre-binding artifact fault"))
				case "conflicting_directory":
					env.TraceDir = root
				}
				return env, nil
			}
			out, err := e.Execute(t.Context(), claim)
			if err == nil || b.calls.Load() != 0 || repo.opens.Load() != 0 || writer.writes.Load() != 0 {
				t.Fatal("invalid/late reply started execution", err)
			}
			if mode == "late_success" || mode == "error_with_resource" {
				if out.StopService || out.Snapshot.Status != run.Interrupted || repo.finals.Load() != 1 || writer.seals.Load() != 1 {
					t.Fatal("returned ownership leaked or invented success", err)
				}
				assertArtifactState(t, root, claim.Binding.RunID, "sealed")
			} else {
				if !out.StopService || repo.finals.Load() != 0 {
					t.Fatal("invalid capability obtained terminal ACK", err)
				}
				state := "ready"
				if mode == "conflicting_directory" {
					state = "sealed"
				}
				assertArtifactState(t, root, claim.Binding.RunID, state)
				if mode != "conflicting_directory" && writer.seals.Load() != 0 {
					t.Fatal("foreign/reused resource sealed")
				}
			}
			noWorkspaceArtifacts(t, claim)
		})
	}
}

func TestArtifactsConcurrentFaultAndFinishJoinWithoutRetry(t *testing.T) {
	authorize, allocator, _, _, _, claim, root := allocatedAuthorizationFixture(t, "fixture", nil)
	env, err := authorize(t.Context(), claim)
	if err != nil {
		t.Fatal(err)
	}
	a := env.Artifacts
	var stopped atomic.Int32
	if err := a.bind(claim, time.Second, func(error) { stopped.Add(1) }); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	writer := &artifactWriterFixture{allocator: allocator}
	writer.write = func(ctx context.Context, allocation workspace.TraceAllocation, name string, data []byte) error {
		close(entered)
		<-release
		return allocator.Write(ctx, allocation, name, data)
	}
	a.writer = writer
	first := make(chan error, 1)
	go func() { _, err := a.spill(t.Context(), "../../untrusted-tool", "first"); first <- err }()
	waitFixture(t, entered)
	if _, err := a.spill(t.Context(), "read_file", "second"); !errors.Is(err, ErrArtifactsUnconfirmed) || stopped.Load() == 0 {
		t.Fatal("concurrency fault neither rejected nor stopped admission", err)
	}
	finished := make(chan error, 1)
	go func() { finished <- a.finish(true) }()
	select {
	case <-first:
		t.Fatal("spill escaped a live writer")
	default:
	}
	select {
	case <-finished:
		t.Fatal("finish escaped a live writer")
	default:
	}
	unblock()
	if err := <-first; !errors.Is(err, ErrArtifactsUnconfirmed) {
		t.Fatal("concurrent fault published success", err)
	}
	if err := <-finished; !errors.Is(err, ErrArtifactsUnconfirmed) {
		t.Fatal("faulted writer sealed", err)
	}
	if writer.writes.Load() != 1 || writer.seals.Load() != 0 {
		t.Fatal("I/O retried or failed allocation sealed")
	}
	if _, err := os.Stat(filepath.Join(a.allocation.Directory, "output_000001.txt")); err != nil {
		t.Fatal("unconfirmed artifact deleted", err)
	}
	assertArtifactState(t, root, claim.Binding.RunID, "ready")
	noWorkspaceArtifacts(t, claim)
}

func TestArtifactsCanceledBeforeIOAndRepeatedFinishNeverRetry(t *testing.T) {
	authorize, allocator, _, _, _, claim, root := allocatedAuthorizationFixture(t, "fixture", nil)
	env, err := authorize(t.Context(), claim)
	if err != nil {
		t.Fatal(err)
	}
	a := env.Artifacts
	var stopped atomic.Int32
	if err := a.bind(claim, time.Second, func(error) { stopped.Add(1) }); err != nil {
		t.Fatal(err)
	}
	writer := &artifactWriterFixture{allocator: allocator}
	a.writer = writer
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if ref, err := a.spill(ctx, "read_file", "canceled"); !errors.Is(err, context.Canceled) || ref != "" || writer.writes.Load() != 0 || a.err() != nil || stopped.Load() != 0 {
		t.Fatal("cancellation before I/O became storage fault", err)
	}
	if err := a.finish(true); err != nil {
		t.Fatal(err)
	}
	if err := a.finish(true); err != nil || writer.seals.Load() != 1 {
		t.Fatal("repeated finish retried seal", err)
	}
	if err := a.bind(claim, time.Second, func(error) {}); !errors.Is(err, ErrConfig) {
		t.Fatal("finished capability reused", err)
	}
	assertArtifactState(t, root, claim.Binding.RunID, "sealed")
	noWorkspaceArtifacts(t, claim)
}
