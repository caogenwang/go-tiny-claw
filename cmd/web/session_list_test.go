package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
)

func (f *historyFixture) ListSessions(_ context.Context, p auth.Principal, g []workspace.GrantedSnapshot, pos *storage.SessionPosition, limit int) ([]storage.SessionDTO, *storage.SessionPosition, error) {
	f.reads++
	f.limit = limit
	if f.during != nil {
		f.during()
	}
	if f.err != nil {
		return nil, nil, f.err
	}
	if p != webOwner || len(g) == 0 || pos != nil {
		return []storage.SessionDTO{}, nil, nil
	}
	return []storage.SessionDTO{{ID: "s_fixture001", CreatedAt: time.UnixMicro(100).UTC(), Corpus: &g[0].PublicCorpus, RecoveryRequired: true}}, &storage.SessionPosition{High: 100, Before: 100, ID: "s_fixture001"}, nil
}
func TestSessionListHTTP(t *testing.T) {
	p, ck, _, _ := runPlatform(t, nil)
	f := &historyFixture{}
	corp := workspace.Corpus{ID: "c_fixture001", Name: "fixture", Directory: "private-source", Version: "v1", SHA256: strings.Repeat("a", 64), Readers: []auth.Principal{webOwner}}
	cat, err := workspace.NewCatalog([]workspace.Corpus{corp})
	if err != nil {
		t.Fatal(err)
	}
	h := &historyReader{db: f, catalog: cat, slots: make(chan struct{}, 1)}
	p.history = h
	get := func(cookie *http.Cookie, q string) *httptest.ResponseRecorder {
		t.Helper()
		w := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
		p.ServeHTTP(w, platformRequest("GET", "/api/v1/sessions"+q, "", cookie, ""))
		return w.ResponseRecorder
	}
	w := get(ck, "")
	var page struct {
		Items []storage.SessionDTO `json:"items"`
		Next  string               `json:"next_cursor"`
	}
	dec := json.NewDecoder(w.Body)
	dec.DisallowUnknownFields()
	if w.Code != 200 || dec.Decode(&page) != nil || len(page.Items) != 1 || !page.Items[0].RecoveryRequired || page.Items[0].Corpus.Name != "fixture" || page.Next == "" || f.limit != 50 {
		t.Fatal("invalid first page", w.Code)
	}
	if w := get(ck, "?limit=100&cursor="+page.Next); w.Code != 200 || w.Body.String() != `{"items":[],"next_cursor":null}` || f.limit != 100 {
		t.Fatal("invalid last page", w.Code)
	}
	var c sessionCursor
	if err := h.cursor.open(sessionListScope, webOwner, "", page.Next, &c); err != nil {
		t.Fatal(err)
	}
	c.Expires = time.Now().Unix() - 1
	expired, _ := h.cursor.seal(sessionListScope, webOwner, "", c)
	wrong, _ := h.cursor.seal(corpusListScope, webOwner, "", c)
	for _, x := range []struct{ q, code string }{{"?cursor=" + expired, "cursor_expired"}, {"?cursor=" + wrong, "invalid_cursor"}, {"?cursor=" + page.Next + "A", "invalid_cursor"}, {"?limit=101", "invalid_request"}} {
		w := get(ck, x.q)
		if w.Code != 400 || !strings.Contains(w.Body.String(), x.code) {
			t.Fatal(x.code, w.Code)
		}
	}
	for _, p2 := range []auth.Principal{{TenantID: webOwner.TenantID, UserID: "other_user"}, {TenantID: "other_tenant", UserID: webOwner.UserID}} {
		cookie, _, err := p.auth.(*auth.Manager).Issue(p2)
		if err != nil {
			t.Fatal(err)
		}
		assertAPIError(t, get(cookie, "?cursor="+page.Next), 400)
	}
	assertAPIError(t, get(nil, ""), 401)
	h.slots <- struct{}{}
	assertAPIError(t, get(ck, ""), 503)
	<-h.slots
	if f.reads != 2 {
		t.Fatal("invalid request reached store")
	}
	f.during = func() {
		if err := cat.SetReaders(corp.ID, nil); err != nil {
			t.Fatal(err)
		}
	}
	w = get(ck, "")
	assertAPIError(t, w, 503)
	if strings.Contains(w.Body.String(), "s_fixture001") {
		t.Fatal("stale row disclosed")
	}
	f.during = nil
	f.err = errors.New("private fixture error")
	assertAPIError(t, get(ck, ""), 503)
}
