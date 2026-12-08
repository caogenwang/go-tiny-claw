package main

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
)

func (h *historyReader) serveRuns(w http.ResponseWriter, r *http.Request, p auth.Principal, sid string) {
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		unavailable(w)
		return
	}
	source, err := h.source(r.Context(), p, sid)
	if err != nil {
		writeRunError(w, err)
		return
	}
	q := r.URL.Query()
	limit := 50
	if s := q.Get("limit"); s != "" {
		limit, _ = strconv.Atoi(s)
	}
	var pos *storage.RunPosition
	now := time.Now()
	expiry := now.Add(24 * time.Hour).Unix()
	if q.Has("cursor") {
		c, err := h.cursor.decode(p, sid, q.Get("cursor"), now)
		if errors.Is(err, errExpiredRunCursor) {
			writeAPIError(w, 400, "cursor_expired", "列表游标已过期，请重新读取首页", nil)
			return
		}
		if err != nil {
			writeAPIError(w, 400, "invalid_cursor", "列表游标无效", nil)
			return
		}
		pos, expiry = &c.RunPosition, c.Expires
	}
	items, next, err := h.db.ListRuns(r.Context(), p, sid, pos, limit)
	if err != nil {
		writeRunError(w, err)
		return
	}
	page := struct {
		Items []run.Snapshot `json:"items"`
		Next  *string        `json:"next_cursor"`
	}{Items: items}
	if next != nil {
		token, err := h.cursor.encode(p, sid, runCursor{*next, expiry})
		if err != nil {
			writeRunError(w, err)
			return
		}
		page.Next = &token
	}
	h.sendPage(w, r, p, source, page, false)
}
