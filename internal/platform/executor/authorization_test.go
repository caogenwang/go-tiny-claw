package executor

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/modelcall"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
	"github.com/caogenwang/go-tiny-claw/internal/policy"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// Immutable PostgreSQL-source stand-in only, not a Web fallback database.
type authorizationReaderFixture struct {
	source storage.AuthorizationSource
	err    error
	after  func()
	calls  atomic.Int32
}

func (r *authorizationReaderFixture) SessionAuthorization(ctx context.Context, p auth.Principal, sid string) (storage.AuthorizationSource, error) {
	r.calls.Add(1)
	if err := ctx.Err(); err != nil {
		return storage.AuthorizationSource{}, err
	}
	if r.after != nil {
		r.after()
	}
	if r.err != nil {
		return storage.AuthorizationSource{}, r.err
	}
	if p != r.source.Journal.Owner || sid != r.source.Journal.ID {
		return storage.AuthorizationSource{}, workspace.ErrNotFound
	}
	return r.source, nil
}

func workspaceAuthorizationFixture(t *testing.T, confirm bool) (Authorize, *authorizationReaderFixture, *workspace.Manager, *workspace.Catalog, storage.ClaimedRun, string) {
	t.Helper()
	return workspaceAuthorizationFixtureWithText(t, confirm, "approved fixture")
}

func workspaceAuthorizationFixtureWithText(t *testing.T, confirm bool, text string) (Authorize, *authorizationReaderFixture, *workspace.Manager, *workspace.Catalog, storage.ClaimedRun, string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	roots := workspace.Roots{Corpora: filepath.Join(base, "corpora"), Workspaces: filepath.Join(base, "workspaces"), State: filepath.Join(base, "state")}
	traceRoot := filepath.Join(base, "traces")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{roots.Corpora, roots.Workspaces, roots.State, traceRoot} {
		must(os.Mkdir(dir, 0700))
	}
	published := filepath.Join(roots.Corpora, "v1")
	must(os.Mkdir(published, 0700))
	must(os.WriteFile(filepath.Join(published, "safe.txt"), []byte(text), 0444))
	must(os.Chmod(published, 0555))
	t.Cleanup(func() { os.Chmod(published, 0700) })
	digest, err := workspace.Fingerprint(context.Background(), published, workspace.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	owner := auth.Principal{TenantID: "fixture_tenant", UserID: "fixture_user"}
	catalog, err := workspace.NewCatalog([]workspace.Corpus{{ID: "c_fixture001", Name: "fixture", Version: "v1", Directory: "v1", SHA256: digest, Readers: []auth.Principal{owner}}})
	if err != nil {
		t.Fatal(err)
	}
	manager, err := workspace.NewManager(roots, catalog, workspace.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { manager.Close() })
	w, err := manager.Prepare(context.Background(), owner, "c_fixture001")
	if err != nil {
		t.Fatal(err)
	}
	if confirm {
		must(manager.Confirm(w.Journal.ID))
	}
	claim := storage.ClaimedRun{SessionID: w.Journal.ID, Owner: owner, WorkDir: w.WorkDir, Model: "synthetic_protocol", Prompt: "read fixture", Binding: storage.RunBinding{RunID: "r_fixture001", DeploymentID: "fixture_deployment", InstanceID: "fixture_instance", Generation: "fixture_generation"}}
	must(os.Mkdir(filepath.Join(traceRoot, claim.Binding.RunID), 0700))
	reader := &authorizationReaderFixture{source: storage.AuthorizationSource{Journal: w.Journal, WorkDir: w.WorkDir, Model: claim.Model}}
	authorize, err := NewWorkspaceAuthorizer(reader, manager, claim.Model, traceRoot)
	if err != nil {
		t.Fatal(err)
	}
	return authorize, reader, manager, catalog, claim, traceRoot
}

func TestWorkspaceAuthorizerUsesCurrentDBEvidenceAndSharedConfinedReader(t *testing.T) {
	authorize, reader, _, catalog, claim, traceRoot := workspaceAuthorizationFixture(t, true)
	env, err := authorize(context.Background(), claim)
	if err != nil || env.TraceDir != filepath.Join(traceRoot, claim.Binding.RunID) || env.Business.EnableSubagent || env.Business.Prompt.Dynamic != nil {
		t.Fatal("unsafe environment", err)
	}
	registered := env.Business.Tools("/ignored/untrusted/path")
	if len(registered) != 1 {
		t.Fatal("extra tool capability")
	}
	if _, ok := registered[0].(*workspace.ReadTool); !ok {
		t.Fatal("nonconfined tool substituted")
	}
	if got, err := registered[0].Execute(context.Background(), json.RawMessage(`{"path":"safe.txt"}`)); err != nil || got != "approved fixture" {
		t.Fatal(got, err)
	}
	for _, path := range []string{"../.owner", claim.WorkDir, ".claw/traces/private.json"} {
		raw, _ := json.Marshal(map[string]string{"path": path})
		if got, err := registered[0].Execute(context.Background(), raw); got != "" || errkind.Of(err) != errkind.Denied {
			t.Fatal("tool root escaped", err)
		}
	}
	if env.Business.Policy(context.Background(), policy.Call{Known: true, Tool: "bash"}).Decision != policy.Deny {
		t.Fatal("write/execute policy expanded")
	}
	if _, err := authorize(context.Background(), claim); err != nil || reader.calls.Load() != 2 {
		t.Fatal("authorization cached instead of reread", err)
	}
	if err := catalog.SetReaders(reader.source.Journal.CorpusID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := authorize(context.Background(), claim); !errors.Is(err, workspace.ErrNotFound) {
		t.Fatal("revocation not checked", err)
	}
}

func TestWorkspaceAuthorizerRejectsUnconfirmedMismatchedAndLateEvidence(t *testing.T) {
	for _, mode := range []string{"not ready", "model", "workdir", "DB model", "DB owner", "DB ID", "DB path", "DB error", "late return", "missing trace", "old artifact", "trace link", "closed manager"} {
		t.Run(mode, func(t *testing.T) {
			authorize, reader, manager, _, claim, root := workspaceAuthorizationFixture(t, mode != "not ready")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			sentinel := errors.New("fixture DB unavailable")
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			switch mode {
			case "model":
				claim.Model = "foreign_model"
			case "workdir":
				claim.WorkDir = filepath.Join(root, claim.Binding.RunID)
			case "DB model":
				reader.source.Model = "foreign_model"
			case "DB owner":
				reader.source.Journal.Owner.UserID = "foreign_user"
			case "DB ID":
				reader.source.Journal.ID = "s_foreign001"
			case "DB path":
				reader.source.WorkDir = root
			case "DB error":
				reader.err = sentinel
			case "late return":
				reader.after = cancel
			case "missing trace":
				claim.Binding.RunID = "r_missing001"
			case "old artifact":
				must(os.WriteFile(filepath.Join(root, claim.Binding.RunID, "retain"), []byte("existing"), 0600))
			case "trace link":
				name := filepath.Join(root, claim.Binding.RunID)
				must(os.Rename(name, name+"-other"))
				must(os.Symlink(name+"-other", name))
			case "closed manager":
				manager.Close()
			}
			env, err := authorize(ctx, claim)
			if err == nil || env.TraceDir != "" || env.Business.Tools != nil {
				t.Fatal("unconfirmed evidence authorized")
			}
			if mode == "DB error" && !errors.Is(err, sentinel) {
				t.Fatal("DB error became absence", err)
			}
			if mode == "late return" && !errors.Is(err, context.Canceled) {
				t.Fatal("late ACK accepted", err)
			}
			if _, err := os.Stat(claim.WorkDir); err != nil {
				t.Fatal("authorization deleted resource")
			}
		})
	}
}

func TestWorkspaceAuthorizerDenialOrAuthorityLossPreventsModelAndStoreOpen(t *testing.T) {
	for _, loss := range []bool{false, true} {
		t.Run(map[bool]string{false: "grant revoked", true: "authority lost"}[loss], func(t *testing.T) {
			authorize, reader, _, catalog, claim, _ := workspaceAuthorizationFixture(t, true)
			if loss {
				reader.err = errors.New("fixture unavailable")
			} else if err := catalog.SetReaders(reader.source.Journal.CorpusID, nil); err != nil {
				t.Fatal(err)
			}
			b := &backendFixture{}
			e, repo, slots := executorFixture(t, b, nil)
			repo.claim = claim
			e.authorize = authorize
			out, err := e.Execute(context.Background(), claim)
			if err == nil || b.calls.Load() != 0 || repo.opens.Load() != 0 || slots.State().Active != 0 {
				t.Fatal("denial started model/store", err)
			}
			if loss {
				if !out.StopService || !errors.Is(err, ErrAuthorizationUnconfirmed) || repo.finals.Load() != 0 || !e.isStopped() {
					t.Fatal("authority loss became terminal ACK", err)
				}
			} else if out.StopService || out.Snapshot.Status != run.Interrupted || repo.finals.Load() != 1 || e.isStopped() {
				t.Fatal("grant denial stopped whole service or invented success", err)
			}
		})
	}
}

func TestWorkspaceAuthorizerConfigurationRejectsBeforeSourceIO(t *testing.T) {
	_, reader, manager, _, claim, root := workspaceAuthorizationFixture(t, true)
	for _, tc := range []struct {
		source      AuthorizationReader
		manager     *workspace.Manager
		model, root string
	}{
		{nil, manager, claim.Model, root}, {reader, nil, claim.Model, root},
		{reader, manager, "", root}, {reader, manager, claim.Model, "relative"},
	} {
		if _, err := NewWorkspaceAuthorizer(tc.source, tc.manager, tc.model, tc.root); !errors.Is(err, ErrConfig) {
			t.Fatal(err)
		}
	}
	if reader.calls.Load() != 0 {
		t.Fatal("invalid config reached source")
	}
}

func TestWorkspaceAuthorizerFeedsActualHarnessWithConfinedTool(t *testing.T) {
	authorize, _, _, _, claim, _ := workspaceAuthorizationFixture(t, true)
	b := &backendFixture{}
	b.attempt = func(ctx context.Context, messages []schema.Message, defs []schema.ToolDefinition, _ int) (modelcall.Reply, error) {
		if len(defs) != 1 || defs[0].Name != "read_file" {
			t.Error("unapproved tool exposed")
		}
		message := &schema.Message{Role: schema.RoleAssistant, Usage: &schema.Usage{}}
		if b.calls.Load() == 1 {
			message.ToolCalls = []schema.ToolCall{{ID: "fixture_read", Name: "read_file", Arguments: json.RawMessage(`{"path":"safe.txt"}`)}}
		} else {
			found := false
			for _, m := range messages {
				if m.ToolCallID == "fixture_read" && m.Content == "approved fixture" {
					found = true
				}
			}
			if !found {
				t.Error("confined result absent from derived history")
			}
			message.Content = "fixture complete"
		}
		return modelcall.Reply{ResourcesClosed: true, UsageComplete: true, Message: message}, ctx.Err()
	}
	e, repo, slots := executorFixture(t, b, nil)
	repo.claim = claim
	repo.store.events[0].Data, _ = json.Marshal(session.SessionStart{ID: claim.SessionID, WorkDir: claim.WorkDir, Model: claim.Model, FormatVersion: session.FormatVersion})
	e.authorize = authorize
	out, err := e.Execute(context.Background(), claim)
	if err != nil || out.StopService || out.Snapshot.Status != run.Succeeded || b.calls.Load() != 2 || repo.finals.Load() != 1 || slots.State().Active != 0 {
		t.Fatal("authorized harness not completed", out.Snapshot.Status, err)
	}
}
