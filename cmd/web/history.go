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
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
)

type historyStore interface {
	SessionAuthorization(context.Context, auth.Principal, string) (storage.AuthorizationSource, error)
	HistoryPage(context.Context, auth.Principal, string, int64, int) (replay.Page, bool, error)
}

type historyReader struct {
	db      historyStore
	catalog *workspace.Catalog
	slots   chan struct{}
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
	source, err := h.db.SessionAuthorization(r.Context(), p, sid)
	if err != nil {
		writeRunError(w, err)
		return
	}
	allowed := func() bool {
		err := currentGrant(h.catalog, p, source.Journal)
		if errors.Is(err, workspace.ErrCorpusUnavailable) {
			err = workspace.ErrNotFound
		} // history only exposes accessible sessions
		if err != nil {
			writeRunError(w, err)
			return false
		}
		return true
	}
	if !allowed() {
		return
	}
	page, waiting, err := h.db.HistoryPage(r.Context(), p, sid, after, limit)
	if errors.Is(err, replay.ErrCursorAhead) {
		writeAPIError(w, 400, "cursor_out_of_range", "事件游标超过当前会话高水位", nil)
		return
	}
	if err != nil {
		writeRunError(w, err)
		return
	}
	raw, err := json.Marshal(page)
	if err != nil {
		writeAPIError(w, 500, "internal_error", "服务内部错误", err)
		return
	}
	if !allowed() {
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
