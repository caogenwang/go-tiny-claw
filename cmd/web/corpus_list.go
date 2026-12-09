package main

import (
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
)

const corpusListScope = "listCorpora:v1"

type corpusCursor struct {
	After   string `json:"a"`
	High    string `json:"h"`
	Expires int64  `json:"e"`
}

// Catalog IDs and snapshots are immutable for this instance. Re-list the
// current grants at every page; an earlier signed position is never a grant.
func (h *historyReader) serveCorpora(w http.ResponseWriter, r *http.Request, p auth.Principal, cat *workspace.Catalog) {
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
	c := corpusCursor{Expires: now.Add(24 * time.Hour).Unix()}
	if token := q.Get("cursor"); token != "" {
		if h.cursor.open(corpusListScope, p, cat.Generation(), token, &c) != nil || !validCorpusID(c.After) || !validCorpusID(c.High) || c.After >= c.High || c.Expires <= 0 {
			writeAPIError(w, 400, "invalid_cursor", "语料列表游标无效", nil)
			return
		}
		if c.Expires <= now.Unix() {
			writeAPIError(w, 400, "cursor_expired", "列表游标已过期，请重新读取首页", nil)
			return
		}
	}
	items := cat.List(p) // sorted, public fields only, at most 100 configured IDs
	if c.High == "" && len(items) > 0 {
		c.High = items[len(items)-1].ID
	}
	start := sort.Search(len(items), func(i int) bool { return items[i].ID > c.After })
	end := sort.Search(len(items), func(i int) bool { return items[i].ID > c.High })
	page := struct {
		Items []workspace.PublicCorpus `json:"items"`
		Next  *string                  `json:"next_cursor"`
	}{Items: items[start:min(end, start+limit)]}
	if end-start > limit {
		c.After = page.Items[len(page.Items)-1].ID
		token, err := h.cursor.seal(corpusListScope, p, cat.Generation(), c)
		if err != nil {
			writeRunError(w, err)
			return
		}
		page.Next = &token
	}
	sendPage(w, r, page, false, func() error {
		// A grant changed mid-page: reject rather than disclose stale rows.
		for _, item := range page.Items {
			if _, err := cat.Authorized(p, item.ID); err != nil {
				return workspace.ErrBusy
			}
		}
		return nil
	})
}
