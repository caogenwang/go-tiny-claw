package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
)

func (f *historyFixture) ListRuns(_ context.Context, p auth.Principal, sid string, pos *storage.RunPosition, limit int) ([]run.Snapshot, *storage.RunPosition, error) {
	f.reads++
	f.limit = limit
	if f.during != nil {
		f.during()
	}
	if p != f.j.Owner || sid != f.j.ID {
		return nil, nil, workspace.ErrNotFound
	}
	s := queuedSnapshot("r_fixture001")
	key := storage.RunPosition{High: s.CreatedAt.UnixMicro(), Before: s.CreatedAt.UnixMicro(), ID: s.ID}
	if pos != nil {
		if *pos != key {
			return nil, nil, errors.New("unexpected position")
		}
		return []run.Snapshot{}, nil, nil
	}
	return []run.Snapshot{s}, &key, nil
}

func TestRunListHTTP(t *testing.T) {
	p, cookie, csrf, do := runPlatform(t, nil)
	sid := "s_fixture001"
	path := "/api/v1/sessions/" + sid + "/runs"
	f := &historyFixture{j: workspace.Journal{Owner: webOwner, ID: sid}}
	h := &historyReader{db: f, slots: make(chan struct{}, 1)}
	p.history = h
	get := func(q string) *httptest.ResponseRecorder {
		t.Helper()
		w := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
		p.ServeHTTP(w, platformRequest("GET", path+q, "", cookie, csrf))
		return w.ResponseRecorder
	}
	w := get("")
	var page struct {
		Next  string `json:"next_cursor"`
		Items []run.Snapshot
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || page.Next == "" || len(page.Items) != 1 || f.limit != 50 {
		t.Fatal("first page", w.Code)
	}
	if w := get("?cursor=" + page.Next + "&limit=100"); w.Code != 200 || w.Body.String() != `{"items":[],"next_cursor":null}` || f.limit != 100 {
		t.Fatal("last page", w.Code)
	}
	c, err := h.cursor.decode(webOwner, sid, page.Next, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	c.Expires = time.Now().Add(-time.Second).Unix()
	expired, _ := h.cursor.encode(webOwner, sid, c)
	for _, x := range []struct{ query, code string }{{"?cursor=" + expired, "cursor_expired"}, {"?cursor=invalid", "invalid_cursor"}, {"?cursor=", "invalid_cursor"}, {"?cursor=" + strings.Repeat("X", 513), "invalid_cursor"}, {"?limit=101", "invalid_request"}} {
		w := get(x.query)
		if w.Code != 400 || !strings.Contains(w.Body.String(), `"`+x.code+`"`) {
			t.Fatal(x.code, w.Code)
		}
	}
	h.slots <- struct{}{}
	assertAPIError(t, get(""), 503)
	<-h.slots
	if f.reads != 2 {
		t.Fatal("bad or overloaded request read the DB")
	}
	corpus := workspace.Corpus{ID: "c_fixture001", Version: "v1", Name: "test", SHA256: strings.Repeat("a", 64), Directory: "fixture", Readers: []auth.Principal{webOwner}}
	h.catalog, err = workspace.NewCatalog([]workspace.Corpus{corpus})
	if err != nil {
		t.Fatal(err)
	}
	f.j.CorpusID, f.j.CorpusVersion, f.j.CorpusSHA256 = corpus.ID, corpus.Version, corpus.SHA256
	f.during = func() {
		if err := h.catalog.SetReaders(corpus.ID, nil); err != nil {
			t.Fatal(err)
		}
	}
	assertAPIError(t, get("?cursor="+page.Next), 404)
	assertAPIError(t, get(""), 404)
	if f.reads != 3 {
		t.Fatal("read without current grant")
	}
	assertAPIError(t, do("GET", "/api/v1/sessions/"+sid+"/stream", ""), 503)
}

func TestRunCursorBindingAndKeyLifecycle(t *testing.T) {
	root := t.TempDir()
	k, err := openCursorKey(root)
	if err != nil {
		t.Fatal(err)
	}
	again, err := openCursorKey(root)
	if err != nil || k != again {
		t.Fatal("key changed")
	}
	sid := "s_fixture001"
	now := time.Now()
	c := runCursor{storage.RunPosition{High: 1000, Before: 500, ID: "r_fixture001"}, now.Add(24 * time.Hour).Unix()}
	token, err := k.encode(webOwner, sid, c)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := again.decode(webOwner, sid, token, now); got != c || err != nil {
		t.Fatal("valid cursor lost")
	}
	for _, scope := range []struct {
		p        auth.Principal
		sid, tok string
	}{{auth.Principal{TenantID: webOwner.TenantID, UserID: "another_user"}, sid, token}, {auth.Principal{TenantID: "another_tenant", UserID: webOwner.UserID}, sid, token}, {webOwner, "s_another001", token}, {webOwner, sid, token + "A"}} {
		if _, err := k.decode(scope.p, scope.sid, scope.tok, now); !errors.Is(err, errInvalidRunCursor) {
			t.Fatal("scope/tamper not rejected")
		}
	}
	if _, err := k.decode(webOwner, sid, token, time.Unix(c.Expires, 0)); !errors.Is(err, errExpiredRunCursor) {
		t.Fatal("expiry boundary")
	}
	for _, name := range []string{"short", "perms", "symlink", "hardlink"} {
		t.Run(name, func(t *testing.T) {
			path := t.TempDir()
			target := filepath.Join(path, "list-cursor.key")
			var err error
			switch name {
			case "short":
				err = os.WriteFile(target, []byte("bad"), 0600)
			case "perms":
				err = os.WriteFile(target, make([]byte, 32), 0600)
				if err == nil {
					err = os.Chmod(target, 0644)
				}
			case "symlink":
				err = os.Symlink(filepath.Join(root, "list-cursor.key"), target)
			case "hardlink":
				err = os.Link(filepath.Join(root, "list-cursor.key"), target)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := openCursorKey(path); err == nil {
				t.Fatal("unsafe key accepted")
			}
		})
	}
}
