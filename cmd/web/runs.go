package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	platformrun "github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/scheduler"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// runService is the trusted boundary behind submitRun/getRun/cancelRun. The
// HTTP layer has already authenticated, checked CSRF and owner-bound the target;
// implementations still scope every query by principal. nil keeps the 503 gate.
type runService interface {
	Submit(ctx context.Context, p auth.Principal, sid, key, prompt string) (storage.AcceptedRun, error)
	Get(ctx context.Context, p auth.Principal, rid string) (platformrun.Snapshot, error)
	Cancel(ctx context.Context, p auth.Principal, rid string) (platformrun.Snapshot, error)
}

// runStore is the subset of *storage.DB used by durableRuns; a private test seam.
type runStore interface {
	SessionAuthorization(context.Context, auth.Principal, string) (storage.AuthorizationSource, error)
	AcceptRun(context.Context, *scheduler.Permit, auth.Principal, string, string, string, storage.QueueLimits) (storage.AcceptedRun, error)
	GetRun(context.Context, auth.Principal, string) (platformrun.Snapshot, error)
	CancelRun(context.Context, auth.Principal, string) (platformrun.Snapshot, error)
}

// durableRuns re-checks the CURRENT corpus grant before every submission,
// including same-key replay, so a revoked grant cannot read a cached response.
// A grant revoked after acceptance is caught again by the executor before any
// model call; acceptance is not execution authorization.
type durableRuns struct {
	db      runStore
	permit  *scheduler.Permit
	catalog *workspace.Catalog
	limits  storage.QueueLimits
	notify  func() // Coalesced Worker wakeup after a confirmed queue change.
	lost    func() // Stops admission/scheduling when the instance permit is lost.
}

func (d *durableRuns) Submit(ctx context.Context, p auth.Principal, sid, key, prompt string) (storage.AcceptedRun, error) {
	source, err := d.db.SessionAuthorization(ctx, p, sid)
	if err != nil {
		return storage.AcceptedRun{}, err
	}
	if source.Business {
		return storage.AcceptedRun{}, storage.ErrBusinessKind
	}
	if err := currentGrant(d.catalog, p, source.Journal); err != nil {
		return storage.AcceptedRun{}, err
	}
	accepted, err := d.db.AcceptRun(ctx, d.permit, p, sid, key, prompt, d.limits)
	d.observe(err)
	if err != nil {
		return storage.AcceptedRun{}, err // Commit uncertainty is not an ACK.
	}
	if !accepted.Replayed && d.notify != nil {
		d.notify()
	}
	return accepted, nil
}

func (d *durableRuns) Get(ctx context.Context, p auth.Principal, rid string) (platformrun.Snapshot, error) {
	return d.db.GetRun(ctx, p, rid)
}

func (d *durableRuns) Cancel(ctx context.Context, p auth.Principal, rid string) (platformrun.Snapshot, error) {
	snap, err := d.db.CancelRun(ctx, p, rid)
	if err == nil && d.notify != nil {
		d.notify() // A canceled queued run may unblock the same session's FIFO.
	}
	return snap, err
}

func (d *durableRuns) observe(err error) {
	if errors.Is(err, scheduler.ErrPermitLost) && d.lost != nil {
		d.lost()
	}
}

// currentGrant: an empty-corpus session needs no grant. Otherwise the reader
// must still be granted the SAME pinned version/content; revocation is 404,
// a changed snapshot under the ID is 409 corpus_unavailable.
func currentGrant(c *workspace.Catalog, p auth.Principal, j workspace.Journal) error {
	if j.CorpusID == "" {
		if j.CorpusVersion != "" || j.CorpusSHA256 != "" {
			return workspace.ErrReconcile
		}
		return nil
	}
	corpus, err := c.Authorized(p, j.CorpusID)
	if err != nil {
		return workspace.ErrNotFound
	}
	if corpus.Version != j.CorpusVersion || corpus.SHA256 != j.CorpusSHA256 {
		return workspace.ErrCorpusUnavailable
	}
	return nil
}

func (p *webPlatform) submitRun(w http.ResponseWriter, r *http.Request, principal auth.Principal, sid string, body platformBody) {
	accepted, err := p.runs.Submit(r.Context(), principal, sid, body.key, body.prompt)
	if err != nil {
		writeRunError(w, err)
		return
	}
	writeAcceptedRun(w, accepted)
}

func writeAcceptedRun(w http.ResponseWriter, accepted storage.AcceptedRun) {
	// The first durable response bytes are replayed verbatim; never re-encoded.
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Location", accepted.Location())
	w.WriteHeader(http.StatusAccepted)
	w.Write(accepted.Response)
}

func (p *webPlatform) runSnapshot(w http.ResponseWriter, r *http.Request, principal auth.Principal, rid string, cancel bool) {
	var snap platformrun.Snapshot
	var err error
	var result *storage.BusinessResult
	if cancel {
		snap, err = p.runs.Cancel(r.Context(), principal, rid)
	} else if p.business != nil {
		snap, result, err = p.business.db.GetRunDetail(r.Context(), principal, rid)
	} else {
		snap, err = p.runs.Get(r.Context(), principal, rid)
	}
	if err == nil {
		if invalid := snap.Validate(); invalid != nil { // Never emit a malformed DTO.
			err = errors.Join(session.ErrCorrupt, invalid)
		}
	}
	if err != nil {
		writeRunError(w, err)
		return
	}
	raw, err := json.Marshal(struct {
		platformrun.Snapshot
		BusinessResult *storage.BusinessResult `json:"business_result,omitempty"`
	}{snap, result})
	if err != nil {
		writeRunError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(raw)
}

// writeRunError maps only known trusted classes. Anything else, including
// commit/permit uncertainty, is a retryable 503: the client must query or retry
// with the ORIGINAL key, never switch keys. Raw causes stay in server logs.
func writeRunError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, workspace.ErrNotFound):
		writeAPIError(w, 404, "not_found", "资源不存在或不可访问", nil)
	case errors.Is(err, storage.ErrRecoveryRequired):
		writeAPIError(w, 409, "recovery_required", "会话已中断，请确认后重开新会话", nil)
	case errors.Is(err, storage.ErrBusinessContext):
		writeAPIError(w, 409, "business_context_stale", "补问已失效，请刷新后重新选择", nil)
	case errors.Is(err, storage.ErrBusinessSessionUsed):
		writeAPIError(w, 409, "business_session_used", "此业务会话已接收请求", nil)
	case errors.Is(err, storage.ErrBusinessKind):
		writeAPIError(w, 409, "session_mode_mismatch", "请求模式与会话不匹配", nil)
	case errors.Is(err, storage.ErrIdempotencyConflict):
		writeAPIError(w, 409, "idempotency_conflict", "幂等键已用于不同请求", nil)
	case errors.Is(err, storage.ErrDeletionInProgress):
		writeAPIError(w, 409, "deletion_in_progress", "会话删除仍在处理中，请稍后重试", nil)
	case errors.Is(err, workspace.ErrCorpusUnavailable):
		writeAPIError(w, 409, "corpus_unavailable", "会话的语料快照当前不可用", nil)
	case errors.Is(err, storage.ErrQuota):
		w.Header().Set("Retry-After", "5")
		writeAPIError(w, 429, "quota_exceeded", "任务额度已满，请稍后再试", nil)
	case errors.Is(err, session.ErrCorrupt), errors.Is(err, workspace.ErrReconcile), errors.Is(err, storage.ErrRunInput):
		writeAPIError(w, 500, "internal_error", "服务内部错误", err)
	default: // ErrOverload, DB/permit/commit uncertainty, request cancellation.
		w.Header().Set("Retry-After", "1")
		writeAPIError(w, 503, "service_unavailable", "服务暂不可用；如已提交，请用原幂等键查询或重试", err)
	}
}
