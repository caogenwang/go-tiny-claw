package executor

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/caogenwang/go-tiny-claw/internal/business"
	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
	"github.com/caogenwang/go-tiny-claw/internal/tools"
)

var ErrAuthorizationUnconfirmed = errors.New("production authorization authority unconfirmed")

// AuthorizationReader is the immutable, owner-bound PostgreSQL source. It must
// honor ctx and must never infer provenance from Claim/request/cache alone.
type AuthorizationReader interface {
	SessionAuthorization(context.Context, auth.Principal, string) (storage.AuthorizationSource, error)
}

var _ AuthorizationReader = (*storage.DB)(nil)

func authorizationFailure(ctx context.Context, err error) error {
	if cause := ctx.Err(); cause != nil {
		return cause
	}
	if errors.Is(err, workspace.ErrNotFound) {
		return err
	} // A current grant denial is not authority loss.
	return errors.Join(ErrAuthorizationUnconfirmed, err)
}

// NewWorkspaceAuthorizer retains the prepared-directory compatibility adapter.
// It does not bound default harness trace/spill bytes. New production lifecycle
// assembly must use NewWorkspaceAuthorizerWithArtifacts instead; neither starts
// HTTP/Worker work or owns the service's allocator, DB or single-instance permit.
func NewWorkspaceAuthorizer(source AuthorizationReader, manager *workspace.Manager, model, traceRoot string) (Authorize, error) {
	if !filepath.IsAbs(traceRoot) {
		return nil, ErrConfig
	}
	return newWorkspaceAuthorizer(source, manager, model, func(ctx context.Context, claim storage.ClaimedRun, env *Environment) error {
		trace, err := manager.TraceDirectory(ctx, traceRoot, claim.Binding.RunID)
		if err != nil {
			return authorizationFailure(ctx, err)
		}
		env.TraceDir = trace
		return nil
	})
}

// NewWorkspaceAuthorizerWithArtifacts prepares a fresh, reserved run capability
// only AFTER current DB/source/ready/grant checks. The allocator must have been
// opened under the same service permit/Manager lifecycle. Retained allocations
// are never reused to execute. Prepare failure never falls back to a directory.
func NewWorkspaceAuthorizerWithArtifacts(source AuthorizationReader, manager *workspace.Manager, model string, allocator *workspace.TraceAllocator) (Authorize, error) {
	if allocator == nil {
		return nil, ErrConfig
	}
	return newWorkspaceAuthorizer(source, manager, model, func(ctx context.Context, claim storage.ClaimedRun, env *Environment) error {
		allocation, err := allocator.Prepare(ctx, claim.Owner, claim.SessionID, claim.Binding.RunID)
		if err != nil {
			if errors.Is(err, workspace.ErrQuota) || (ctx.Err() != nil && !errors.Is(err, workspace.ErrTraceUnconfirmed)) {
				return err // No allocation I/O was acknowledged; no model/store starts.
			}
			return errors.Join(ErrArtifactsUnconfirmed, err)
		}
		env.Artifacts = newArtifacts(allocator, allocation)
		artifacts := env.Artifacts
		env.Business.Tools = func(string) []tools.BaseTool {
			return []tools.BaseTool{workspace.NewReadToolWithCloseFault(claim.WorkDir, func(err error) { artifacts.fail(err) })}
		}
		return nil
	})
}

func newWorkspaceAuthorizer(source AuthorizationReader, manager *workspace.Manager, model string, outputs func(context.Context, storage.ClaimedRun, *Environment) error) (Authorize, error) {
	if source == nil || manager == nil || model == "" {
		return nil, ErrConfig
	}
	return func(ctx context.Context, claim storage.ClaimedRun) (Environment, error) {
		if ctx == nil {
			return Environment{}, ErrConfig
		}
		if err := ctx.Err(); err != nil {
			return Environment{}, err
		}
		if !claim.Owner.Valid() || !workspace.ValidSessionID(claim.SessionID) || !workspace.ValidRunID(claim.Binding.RunID) || claim.Model != model {
			return Environment{}, ErrConfig
		}
		evidence, err := source.SessionAuthorization(ctx, claim.Owner, claim.SessionID)
		if err != nil {
			return Environment{}, authorizationFailure(ctx, err)
		}
		if err := ctx.Err(); err != nil {
			return Environment{}, err
		}
		if evidence.Journal.ID != claim.SessionID || evidence.Journal.Owner != claim.Owner || evidence.WorkDir != claim.WorkDir || evidence.Model != claim.Model {
			return Environment{}, errors.Join(ErrAuthorizationUnconfirmed, storage.ErrExecution)
		}
		ready, err := manager.ReadyWorkspace(ctx, evidence.Journal)
		if err != nil {
			return Environment{}, authorizationFailure(ctx, err)
		}
		if ready.WorkDir != evidence.WorkDir {
			return Environment{}, errors.Join(ErrAuthorizationUnconfirmed, storage.ErrExecution)
		}
		env := Environment{Business: business.Business{
			Name:   "web",
			Prompt: business.PromptLayers{Role: "你是只读工作区助手。仅使用当前私有工作区中获准的资料回答问题。"},
			Tools:  func(string) []tools.BaseTool { return []tools.BaseTool{workspace.NewReadTool(ready.WorkDir)} },
		}}
		if err := outputs(ctx, claim, &env); err != nil {
			return Environment{Artifacts: env.Artifacts}, err
		}
		if err := validateEnvironment(&env, ready.WorkDir); err != nil {
			return Environment{Artifacts: env.Artifacts}, authorizationFailure(ctx, err)
		}
		if err := ctx.Err(); err != nil {
			return Environment{Artifacts: env.Artifacts}, err
		}
		return env, nil
	}, nil
}
