package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
)

func TestCorpusListPagesAndCurrentGrants(t *testing.T) {
	p, c, _, _ := runPlatform(t, nil)
	m := p.auth.(*auth.Manager)
	var entries []workspace.Corpus
	for i := 0; i < 53; i++ {
		item := workspace.Corpus{ID: fmt.Sprintf("c_%08d", i), Name: "fixture", Version: "v1", Directory: "private-source", SHA256: strings.Repeat("a", 64), Readers: []auth.Principal{webOwner}}
		if i == 52 {
			item.Readers = nil
		}
		entries = append(entries, item)
	}
	var err error
	p.catalog, err = workspace.NewCatalog(entries)
	if err != nil {
		t.Fatal(err)
	}
	p.history = &historyReader{slots: make(chan struct{}, 2)}
	get := func(cookie *http.Cookie, q string) *httptest.ResponseRecorder {
		t.Helper()
		w := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
		p.ServeHTTP(w, platformRequest("GET", "/api/v1/corpora"+q, "", cookie, ""))
		return w.ResponseRecorder
	}
	type page struct {
		Items []workspace.PublicCorpus `json:"items"`
		Next  *string                  `json:"next_cursor"`
	}
	read := func(q string) page {
		t.Helper()
		w := get(c, q)
		var got page
		d := json.NewDecoder(w.Body)
		d.DisallowUnknownFields()
		if w.Code != 200 || d.Decode(&got) != nil || got.Items == nil {
			t.Fatal("bad page or private fields", w.Code)
		}
		return got
	}
	a := read("")
	if len(a.Items) != 50 || a.Next == nil || a.Items[49].ID != entries[49].ID {
		t.Fatal("default limit or order")
	}
	token := *a.Next
	if err := p.catalog.SetReaders(entries[50].ID, nil); err != nil {
		t.Fatal(err)
	}
	if err := p.catalog.SetReaders(entries[52].ID, []auth.Principal{webOwner}); err != nil {
		t.Fatal(err)
	}
	b := read("?cursor=" + token)
	if len(b.Items) != 1 || b.Items[0].ID != entries[51].ID || b.Next != nil {
		t.Fatal("revoked or beyond original high ID")
	}
	if len(read("?limit=100").Items) != 52 {
		t.Fatal("new first page must reflect grant changes")
	}
	for _, other := range []auth.Principal{{TenantID: webOwner.TenantID, UserID: "other"}, {TenantID: "other", UserID: webOwner.UserID}} {
		ck, _, err := m.Issue(other)
		if err != nil {
			t.Fatal(err)
		}
		assertAPIError(t, get(ck, "?cursor="+token), 400)
		w := get(ck, "")
		if w.Code != 200 || w.Body.String() != `{"items":[],"next_cursor":null}` {
			t.Fatal("non-owner received entries")
		}
	}
	var pos corpusCursor
	key := p.history.cursor
	if err := key.open(corpusListScope, webOwner, p.catalog.Generation(), token, &pos); err != nil {
		t.Fatal(err)
	}
	pos.Expires = time.Now().Unix() - 1
	expired, _ := key.seal(corpusListScope, webOwner, p.catalog.Generation(), pos)
	wrongOp, _ := key.seal("listRuns:v1", webOwner, p.catalog.Generation(), pos)
	for _, tc := range []struct{ query, code string }{{"?cursor=" + expired, "cursor_expired"}, {"?cursor=" + wrongOp, "invalid_cursor"}, {"?cursor=" + token + "A", "invalid_cursor"}, {"?limit=101", "invalid_request"}} {
		w := get(c, tc.query)
		if w.Code != 400 || !strings.Contains(w.Body.String(), tc.code) {
			t.Fatal(tc.code, w.Code)
		}
	}
	// Reordering config and changing readers between boots do not change the
	// immutable snapshot set. A changed member, version or content hash does.
	reload := func(items []workspace.Corpus) {
		t.Helper()
		p.catalog, err = workspace.NewCatalog(items)
		if err != nil {
			t.Fatal(err)
		}
	}
	reordered := slices.Clone(entries)
	slices.Reverse(reordered)
	reload(reordered)
	if len(read("?cursor="+token).Items) != 2 {
		t.Fatal("same registry lost position")
	}
	newVersion, newDigest := slices.Clone(entries), slices.Clone(entries)
	newVersion[0].Version = "v2"
	newDigest[0].SHA256 = strings.Repeat("b", 64)
	for _, changed := range [][]workspace.Corpus{entries[1:], newVersion, newDigest} {
		reload(changed)
		w := get(c, "?cursor="+token)
		if w.Code != 400 || !strings.Contains(w.Body.String(), `"invalid_cursor"`) {
			t.Fatal("accepted cursor from another snapshot set", w.Code)
		}
	}
	assertAPIError(t, get(nil, ""), 401)
	p.history.slots <- struct{}{}
	p.history.slots <- struct{}{}
	assertAPIError(t, get(c, ""), 503)
}
func TestWorkspacePublicAssets(t *testing.T) {
	p := &webPlatform{}
	for _, route := range []string{"/", "/assets/workspace.js", "/assets/workspace.css"} {
		w := httptest.NewRecorder()
		p.ServeHTTP(w, httptest.NewRequest("GET", route, nil))
		csp := w.Header().Get("Content-Security-Policy")
		if w.Code != 200 || !strings.Contains(csp, "form-action 'none'") || !strings.Contains(csp, "style-src 'self'") || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal(route)
		}
		for _, path := range []string{"localStorage", "sessionStorage", "innerHTML", "/api/message", "/api/session\"", "/api/stream"} {
			if strings.Contains(w.Body.String(), path) {
				t.Fatal("unexpected UI dependency", path)
			}
		}
	}
	w := httptest.NewRecorder()
	p.ServeHTTP(w, httptest.NewRequest("GET", "/assets/local-login.json", nil))
	assertAPIError(t, w, 404)
}
