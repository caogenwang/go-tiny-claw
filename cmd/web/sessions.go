package main

import (
	"context"
	"errors"
	"net/http"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// errCreationRetained: a failed creation could not be settled, so its pending
// reservation and/or private workspace are retained and the service stops.
// The client sees a retryable 503 and must keep the ORIGINAL key.
var errCreationRetained = errors.New("session creation evidence retained")

// sessionService is the trusted boundary behind createSession. The HTTP layer
// already authenticated, checked CSRF, the requested corpus grant and restart
// run ownership. nil keeps the 503 gate.
type sessionService interface {
	Create(ctx context.Context, p auth.Principal, corpusID, restartID, key string) ([]byte, error)
	DeleteEmpty(ctx context.Context, p auth.Principal, sid string) error
}

// creationStore is the subset of *storage.DB used by durableSessions.
type creationStore interface {
	RestartSource(context.Context, auth.Principal, string) (workspace.Journal, error)
	SessionAuthorization(context.Context, auth.Principal, string) (storage.AuthorizationSource, error)
	BeginCreation(context.Context, auth.Principal, string, [32]byte) (*storage.Creation, error)
	BindCreation(context.Context, *storage.Creation, workspace.Journal) error
	CompleteCreation(context.Context, *storage.Creation, *workspace.Workspace, string, *workspace.PublicCorpus, string) ([]byte, error)
	ReleaseCreation(context.Context, *storage.Creation, *workspace.Journal) ([]byte, error)
	PrepareSessionDeletion(context.Context, auth.Principal, string) (workspace.Journal, error)
	FinalizeSessionDeletion(context.Context, auth.Principal, string) error
}

// creationWorkspaces is the subset of *workspace.Manager used here.
type creationWorkspaces interface {
	Prepare(context.Context, auth.Principal, string) (*workspace.Workspace, error)
	Confirm(string) error
	ReleaseUncommitted(context.Context, workspace.Journal) error
	RemoveCommitted(context.Context, workspace.Journal) error
}

// durableSessions coordinates the filesystem workspace and the PostgreSQL
// commit, which cannot share one transaction:
//
//	BeginCreation (pending key) → Prepare (private copy) → BindCreation
//	→ permit check → CompleteCreation (session + session/start + response)
//	→ Confirm (filesystem Ready) → 201
//
// A failure before commit is settled with ReleaseCreation, which waits for any
// still-open commit on the row: a committed response is honored, otherwise the
// row is deleted first and only then the self-prepared workspace is removed.
// Anything that cannot be settled is retained and stops the service; startup
// then refuses to run until an administrator investigates. No age/timeout
// takeover and no recursive Reconcile.
type durableSessions struct {
	db          creationStore
	workspaces  creationWorkspaces
	catalog     *workspace.Catalog
	model       string
	checkPermit func(context.Context) error
	fault       func() // Stops admission/scheduling on retained uncertainty.
}

func permitCheck(p *scheduler.Permit) func(context.Context) error {
	return func(ctx context.Context) error {
		return p.Use(ctx, func(scheduler.Identity) error { return nil })
	}
}

func (s *durableSessions) DeleteEmpty(ctx context.Context, p auth.Principal, sid string) error {
	j, err := s.db.PrepareSessionDeletion(ctx, p, sid)
	if err != nil {
		return err
	}
	if err := s.workspaces.RemoveCommitted(context.WithoutCancel(ctx), j); err != nil {
		if s.fault != nil {
			s.fault()
		}
		return errors.Join(errCreationRetained, err)
	}
	if err := s.db.FinalizeSessionDeletion(context.WithoutCancel(ctx), p, sid); err != nil {
		if s.fault != nil {
			s.fault()
		}
		return errors.Join(errCreationRetained, err)
	}
	return nil
}

func (s *durableSessions) Create(ctx context.Context, p auth.Principal, corpusID, restartID, key string) ([]byte, error) {
	requestCorpus := corpusID
	if restartID != "" {
		// Pinned original source, not the caller's choice; status and the
		// current grant are validated before any reservation or copy.
		source, err := s.db.RestartSource(ctx, p, restartID)
		if err != nil {
			return nil, err
		}
		if err := currentGrant(s.catalog, p, source); err != nil {
			return nil, err
		}
		corpusID, requestCorpus = source.CorpusID, ""
	}
	c, err := s.db.BeginCreation(ctx, p, key, storage.CreationFingerprint(requestCorpus, restartID))
	if err != nil {
		return nil, err
	}
	if c.SessionID != "" {
		// Replay: re-authorize the committed session and its corpus grant so a
		// revoked grant never reads the cached response.
		source, err := s.db.SessionAuthorization(ctx, p, c.SessionID)
		if err != nil {
			return nil, err
		}
		if err := currentGrant(s.catalog, p, source.Journal); err != nil {
			return nil, err
		}
		return c.Response, nil
	}
	w, err := s.workspaces.Prepare(ctx, p, corpusID)
	if err != nil {
		if errors.Is(err, workspace.ErrReconcile) {
			return nil, s.retain(err) // Local evidence may remain; keep the row.
		}
		_, releaseErr := s.release(ctx, c, nil, err)
		return nil, releaseErr
	}
	var public *workspace.PublicCorpus
	if w.Journal.CorpusID != "" {
		corpus, err := s.catalog.Authorized(p, w.Journal.CorpusID)
		if err == nil && (corpus.Version != w.Journal.CorpusVersion || corpus.SHA256 != w.Journal.CorpusSHA256) {
			err = workspace.ErrCorpusUnavailable
		}
		if err != nil {
			_, releaseErr := s.release(ctx, c, &w.Journal, err)
			return nil, releaseErr
		}
		public = &workspace.PublicCorpus{ID: corpus.ID, Name: corpus.Name, Version: corpus.Version}
	}
	if err := s.db.BindCreation(ctx, c, w.Journal); err != nil {
		_, releaseErr := s.release(ctx, c, &w.Journal, err)
		return nil, releaseErr
	}
	if err := s.checkPermit(ctx); err != nil {
		return nil, s.retain(err) // Another instance may own the deployment now.
	}
	response, err := s.db.CompleteCreation(ctx, c, w, s.model, public, restartID)
	if err != nil {
		committed, releaseErr := s.release(ctx, c, &w.Journal, err)
		if committed == nil {
			return nil, releaseErr
		}
		response = committed // The error was not a rollback.
	}
	if err := s.workspaces.Confirm(w.Journal.ID); err != nil {
		// Committed but not Ready: execution refuses it until startup confirms.
		return nil, s.retain(err)
	}
	return response, nil
}

// release settles cause. It returns a committed response (no deletion) or the
// original cause after both the row and the self-prepared workspace are gone.
// It uses a context detached from the request: a client disconnect must not
// leave the key in progress. The DB adapter still bounds the operation.
func (s *durableSessions) release(ctx context.Context, c *storage.Creation, j *workspace.Journal, cause error) ([]byte, error) {
	settle := context.WithoutCancel(ctx)
	committed, err := s.db.ReleaseCreation(settle, c, j)
	if err != nil {
		return nil, s.retain(errors.Join(cause, err))
	}
	if committed != nil {
		return committed, nil
	}
	if j != nil {
		if err := s.workspaces.ReleaseUncommitted(settle, *j); err != nil {
			return nil, s.retain(errors.Join(cause, err))
		}
	}
	return nil, cause
}

func (s *durableSessions) retain(err error) error {
	if s.fault != nil {
		s.fault()
	}
	return errors.Join(errCreationRetained, err)
}

func (p *webPlatform) createSession(w http.ResponseWriter, r *http.Request, principal auth.Principal, body platformBody) {
	response, err := p.sessions.Create(r.Context(), principal, body.corpusID, body.restartID, body.key)
	if err != nil {
		writeCreateError(w, err)
		return
	}
	// Exact durable bytes; no Location because there is no single-session GET.
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusCreated)
	w.Write(response)
}

func (p *webPlatform) deleteEmptySession(w http.ResponseWriter, r *http.Request, principal auth.Principal, sid string) {
	if err := p.sessions.DeleteEmpty(r.Context(), principal, sid); err != nil {
		writeDeleteError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeDeleteError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, workspace.ErrNotFound):
		writeAPIError(w, http.StatusNotFound, "not_found", "资源不存在或不可访问", nil)
	case errors.Is(err, storage.ErrSessionBusy):
		writeAPIError(w, http.StatusConflict, "session_busy", "会话仍有运行中的任务，无法删除", nil)
	case errors.Is(err, storage.ErrSessionNotEmpty):
		writeAPIError(w, http.StatusConflict, "session_not_empty", "只有未使用的空工作区可以删除", nil)
	case errors.Is(err, storage.ErrDeletionInProgress):
		writeAPIError(w, http.StatusConflict, "deletion_in_progress", "会话删除仍在处理中，请稍后重试", nil)
	case errors.Is(err, errCreationRetained), errors.Is(err, workspace.ErrReconcile):
		w.Header().Set("Retry-After", "1")
		writeAPIError(w, http.StatusServiceUnavailable, "service_unavailable", "删除状态尚未确认，请稍后重试", err)
	default:
		w.Header().Set("Retry-After", "1")
		writeAPIError(w, http.StatusServiceUnavailable, "service_unavailable", "删除操作暂不可用，请稍后重试", err)
	}
}

func writeCreateError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errCreationRetained):
		w.Header().Set("Retry-After", "1")
		writeAPIError(w, 503, "service_unavailable", "服务暂不可用；请用原幂等键重试", err)
	case errors.Is(err, workspace.ErrNotFound):
		writeAPIError(w, 404, "not_found", "资源不存在或不可访问", nil)
	case errors.Is(err, storage.ErrRestartNotInterrupted):
		writeAPIError(w, 409, "restart_not_interrupted", "只能重开已中断的任务", nil)
	case errors.Is(err, workspace.ErrCorpusUnavailable):
		writeAPIError(w, 409, "corpus_unavailable", "语料快照当前不可用", nil)
	case errors.Is(err, storage.ErrIdempotencyConflict):
		writeAPIError(w, 409, "idempotency_conflict", "幂等键已用于不同请求", nil)
	case errors.Is(err, storage.ErrInProgress):
		w.Header().Set("Retry-After", "1")
		writeAPIError(w, 409, "idempotency_in_progress", "相同请求仍在处理，请稍后用原幂等键重试", nil)
	case errors.Is(err, workspace.ErrQuota):
		w.Header().Set("Retry-After", "5")
		writeAPIError(w, 429, "quota_exceeded", "工作区额度已满", nil)
	case errors.Is(err, session.ErrCorrupt), errors.Is(err, workspace.ErrReconcile):
		writeAPIError(w, 500, "internal_error", "服务内部错误", err)
	default: // ErrBusy, DB/permit uncertainty, request cancellation.
		w.Header().Set("Retry-After", "1")
		writeAPIError(w, 503, "service_unavailable", "服务暂不可用；请用原幂等键重试", err)
	}
}
