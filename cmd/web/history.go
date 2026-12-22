package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/replay"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
)

type historyStore interface {
	ListSessions(context.Context, auth.Principal, []workspace.GrantedSnapshot, *storage.SessionPosition, int) ([]storage.SessionDTO, *storage.SessionPosition, error)
	SessionAuthorization(context.Context, auth.Principal, string) (storage.AuthorizationSource, error)
	RunWindow(context.Context, auth.Principal, string, map[string]int64) ([]run.WindowRow, error)
	HistoryPage(context.Context, auth.Principal, string, int64, int) (replay.Page, bool, error)
	ListRuns(context.Context, auth.Principal, string, *storage.RunPosition, int) ([]run.Snapshot, *storage.RunPosition, error)
}

type historyReader struct {
	cursor  cursorKey
	db      historyStore
	catalog *workspace.Catalog
	slots   chan struct{}
}

// A pinned source is immutable; its catalog grant is not. Page reads for the
// hub and HTTP share this pre-read check; delivery must check again even if
// the bytes came from the shared cache.
func (h *historyReader) grant(p auth.Principal, s storage.AuthorizationSource) error {
	if s.Business {
		return nil
	} // Owner-bound immutable kind, not a corpus grant.
	err := currentGrant(h.catalog, p, s.Journal)
	if errors.Is(err, workspace.ErrCorpusUnavailable) {
		return workspace.ErrNotFound
	}
	return err
}

func (h *historyReader) source(ctx context.Context, p auth.Principal, sid string) (storage.AuthorizationSource, error) {
	source, err := h.db.SessionAuthorization(ctx, p, sid)
	if err != nil {
		return storage.AuthorizationSource{}, err
	}
	return source, h.grant(p, source)
}

func (h *historyReader) readPage(ctx context.Context, p auth.Principal, sid string, after int64, limit int) (replay.Page, bool, storage.AuthorizationSource, error) {
	source, err := h.source(ctx, p, sid)
	if err != nil {
		return replay.Page{}, false, storage.AuthorizationSource{}, err
	}
	page, waiting, err := h.db.HistoryPage(ctx, p, sid, after, limit)
	return page, waiting, source, err
}

func (h *historyReader) streamPage(ctx context.Context, p auth.Principal, sid string, after int64, limit int) (replay.Page, bool, error) {
	page, waiting, source, err := h.readPage(ctx, p, sid, after, limit)
	if err == nil {
		err = h.grant(p, source)
	}
	if err != nil {
		return replay.Page{}, false, err
	}
	return page, waiting, nil
}

func (h *historyReader) streamState(ctx context.Context, p auth.Principal, sid string, known map[string]int64) ([]run.WindowRow, error) {
	source, err := h.source(ctx, p, sid)
	if err != nil {
		return nil, err
	}
	rows, err := h.db.RunWindow(ctx, p, sid, known)
	if err == nil {
		err = h.grant(p, source)
	}
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// Called after identity, session ownership and query syntax checks. Keep page
// buffers bounded even for slow clients; the DB transaction closes before I/O.
func (h *historyReader) serve(w http.ResponseWriter, r *http.Request, p auth.Principal, sid string) {
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		unavailable(w)
		return
	}
	q := r.URL.Query()
	after, _ := strconv.ParseInt(q.Get("after_seq"), 10, 64)
	limit := 100
	if val := q.Get("limit"); val != "" {
		limit, _ = strconv.Atoi(val)
	}
	page, waiting, source, err := h.readPage(r.Context(), p, sid, after, limit)
	if errors.Is(err, replay.ErrEvidenceExpired) {
		streamHTTPError(w, err)
		return
	}
	if errors.Is(err, replay.ErrCursorAhead) {
		writeAPIError(w, 400, "cursor_out_of_range", "事件游标超过当前会话高水位", nil)
		return
	}
	if err != nil {
		writeRunError(w, err)
		return
	}
	h.sendPage(w, r, p, source, page, waiting)
}

func (h *historyReader) sendPage(w http.ResponseWriter, r *http.Request, p auth.Principal, source storage.AuthorizationSource, page any, waiting bool) {
	sendPage(w, r, page, waiting, func() error { return h.grant(p, source) })
}

// No DB transaction or grant lock crosses the bounded network write.
func sendPage(w http.ResponseWriter, r *http.Request, page any, waiting bool, authorize func() error) {
	raw, err := json.Marshal(page)
	if err != nil {
		writeAPIError(w, 500, "internal_error", "服务内部错误", err)
		return
	}
	if err := authorize(); err != nil {
		writeRunError(w, err)
		return
	}
	if r.Context().Err() != nil {
		return
	}
	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Now().Add(30 * time.Second)); err != nil {
		unavailable(w)
		return
	}
	if waiting {
		w.Header().Set("Retry-After", "1")
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	w.WriteHeader(200)
	if n, err := w.Write(raw); err != nil || n != len(raw) || rc.Flush() != nil {
		panic(http.ErrAbortHandler)
	}
	if err := rc.SetWriteDeadline(time.Time{}); err != nil {
		panic(http.ErrAbortHandler)
	}
}
