package main

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
)

const sessionListScope = "listSessions:v1"

type sessionCursor struct {
	storage.SessionPosition
	Expires int64 `json:"e"`
}

func (h *historyReader) serveSessions(w http.ResponseWriter, r *http.Request, p auth.Principal) {
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		unavailable(w)
		return
	}
	q := r.URL.Query()
	limit := 50
	if s := q.Get("limit"); s != "" {
		limit, _ = strconv.Atoi(s)
	}
	now := time.Now()
	expiry := now.Add(24 * time.Hour).Unix()
	conversation := q.Get("conversation_id")
	scope := sessionListScope
	if conversation != "" {
		scope = "listBusinessSessions:v1"
	}
	var pos *storage.SessionPosition
	if token := q.Get("cursor"); token != "" {
		var c sessionCursor
		if h.cursor.open(scope, p, conversation, token, &c) != nil || !c.Valid() || c.Expires <= 0 {
			writeAPIError(w, 400, "invalid_cursor", "会话列表游标无效", nil)
			return
		}
		if c.Expires <= now.Unix() {
			writeAPIError(w, 400, "cursor_expired", "列表游标已过期，请重新读取首页", nil)
			return
		}
		pos, expiry = &c.SessionPosition, c.Expires
	}
	var items []storage.SessionDTO
	var next *storage.SessionPosition
	var err error
	if conversation != "" {
		store, ok := h.db.(interface {
			ListBusinessSessions(context.Context, auth.Principal, string, *storage.SessionPosition, int) ([]storage.SessionDTO, *storage.SessionPosition, error)
		})
		if !ok {
			unavailable(w)
			return
		}
		items, next, err = store.ListBusinessSessions(r.Context(), p, conversation, pos, limit)
	} else {
		items, next, err = h.db.ListSessions(r.Context(), p, h.catalog.GrantedSnapshots(p), pos, limit)
	}
	if err != nil {
		writeRunError(w, err)
		return
	}
	page := struct {
		Items []storage.SessionDTO `json:"items"`
		Next  *string              `json:"next_cursor"`
	}{Items: items}
	if next != nil {
		token, err := h.cursor.seal(scope, p, conversation, sessionCursor{*next, expiry})
		if err != nil {
			writeRunError(w, err)
			return
		}
		page.Next = &token
	}
	sendPage(w, r, page, false, func() error {
		// Snapshots are immutable in this catalog. Only reader grants can change
		// between the query and delivery. Never send a partial or stale response.
		visible := make(map[string]workspace.PublicCorpus)
		for _, g := range h.catalog.GrantedSnapshots(p) {
			visible[g.ID] = g.PublicCorpus
		}
		for _, s := range items {
			if s.Corpus != nil && visible[s.Corpus.ID] != *s.Corpus {
				return workspace.ErrBusy
			}
		}
		return nil
	})
}
