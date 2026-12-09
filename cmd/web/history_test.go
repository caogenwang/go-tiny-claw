package main

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/replay"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
)

const historyPath = "/api/v1/sessions/s_fixture001/events"

type historyFixture struct {
	j      workspace.Journal
	reads  int
	after  int64
	limit  int
	during func()
	err    error
}

func (f *historyFixture) SessionAuthorization(_ context.Context, p auth.Principal, sid string) (storage.AuthorizationSource, error) {
	if p != f.j.Owner || sid != f.j.ID {
		return storage.AuthorizationSource{}, workspace.ErrNotFound
	}
	return storage.AuthorizationSource{Journal: f.j}, nil
}
func (f *historyFixture) HistoryPage(_ context.Context, p auth.Principal, sid string, after int64, limit int) (replay.Page, bool, error) {
	f.reads++
	f.after = after
	f.limit = limit
	if f.during != nil {
		f.during()
	}
	return replay.Page{NextSeq: "3", HighWaterSeq: "4", HasMore: true, Items: []replay.PublicEvent{}}, true, f.err
}
func (f *historyFixture) RunWindow(_ context.Context, _ auth.Principal, _ string, _ map[string]int64) ([]run.WindowRow, error) {
	f.reads++
	if f.during != nil {
		f.during()
	}
	return []run.WindowRow{{ID: "r_fixture001", Version: 1}}, f.err
}
func TestHistoryHTTP(t *testing.T) {
	p, cookie, csrf, do := runPlatform(t, nil)
	f := &historyFixture{j: workspace.Journal{ID: "s_fixture001", Owner: webOwner}}
	h := &historyReader{db: f, slots: make(chan struct{}, 1)}
	p.history = h
	for _, path := range []string{historyPath + "?limit=501", historyPath + "?after_seq=-1", historyPath + "?limit=2&limit=1"} {
		assertAPIError(t, do("GET", path, ""), 400)
	}
	assertAPIError(t, do("GET", strings.Replace(historyPath, "s_fixture001", "s_foreign001", 1), ""), 404)
	if f.reads != 0 {
		t.Fatal("invalid request reached reader")
	}
	for _, s := range []struct {
		path  string
		after int64
		limit int
	}{{historyPath, 0, 100}, {historyPath + "?after_seq=2&limit=2", 2, 2}} {
		w := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
		p.ServeHTTP(w, platformRequest("GET", s.path, "", cookie, csrf))
		if w.Code != 200 || w.Body.String() != `{"items":[],"next_seq":"3","high_water_seq":"4","has_more":true}` || w.Header().Get("Retry-After") != "1" || f.after != s.after || f.limit != s.limit || len(w.deadlines) != 2 {
			t.Fatal(w.Code, w.Body, w.Header(), f)
		}
	}
	f.err = replay.ErrCursorAhead
	rec := do("GET", historyPath, "")
	assertAPIError(t, rec, 400)
	if !strings.Contains(rec.Body.String(), "cursor_out_of_range") {
		t.Fatal(rec.Body)
	}
	f.err = errors.New("private SQL sentinel")
	rec = do("GET", historyPath, "")
	assertAPIError(t, rec, 503)
	if strings.Contains(rec.Body.String(), "sentinel") {
		t.Fatal("private error leaked")
	}
	h.slots <- struct{}{}
	reads := f.reads
	assertAPIError(t, do("GET", historyPath, ""), 503)
	if f.reads != reads {
		t.Fatal("admission not bounded")
	}
}
func TestHistoryGrantBeforeReadAndDelivery(t *testing.T) {
	p, _, _, do := runPlatform(t, nil)
	c := workspace.Corpus{ID: "c_fixture001", Name: "fixture", Version: "v1", SHA256: strings.Repeat("a", 64), Directory: "fixture"}
	cat, err := workspace.NewCatalog([]workspace.Corpus{c})
	if err != nil {
		t.Fatal(err)
	}
	f := &historyFixture{j: workspace.Journal{ID: "s_fixture001", Owner: webOwner, CorpusID: c.ID, CorpusVersion: c.Version, CorpusSHA256: c.SHA256}}
	p.history = &historyReader{db: f, catalog: cat, slots: make(chan struct{}, 1)}
	assertAPIError(t, do("GET", historyPath, ""), 404)
	if f.reads != 0 {
		t.Fatal("read despite missing grant")
	}
	if err := cat.SetReaders(c.ID, []auth.Principal{webOwner}); err != nil {
		t.Fatal(err)
	}
	f.during = func() {
		if err := cat.SetReaders(c.ID, nil); err != nil {
			t.Fatal(err)
		}
	}
	rec := do("GET", historyPath, "")
	assertAPIError(t, rec, 404)
	if f.reads != 1 || strings.Contains(rec.Body.String(), "next_seq") {
		t.Fatal("page disclosed after revocation")
	}
	// Same source for the shared replay hub; deny both before reading and
	// before handing a freshly projected page to any cache.
	for _, grant := range []bool{false, true} {
		wantReads := f.reads
		if grant {
			if err := cat.SetReaders(c.ID, []auth.Principal{webOwner}); err != nil {
				t.Fatal(err)
			}
			wantReads++ // revoked by the fixture during HistoryPage
		}
		page, _, err := p.history.streamPage(context.Background(), webOwner, f.j.ID, 0, 1)
		if !errors.Is(err, workspace.ErrNotFound) || f.reads != wantReads || page.NextSeq != "" {
			t.Fatal("unauthorized page reached replay hub", err, f.reads)
		}
		if grant {
			if err := cat.SetReaders(c.ID, []auth.Principal{webOwner}); err != nil {
				t.Fatal(err)
			}
			wantReads++
		}
		rows, err := p.history.streamState(context.Background(), webOwner, f.j.ID, nil)
		if !errors.Is(err, workspace.ErrNotFound) || rows != nil || f.reads != wantReads {
			t.Fatal("unauthorized state reached replay hub", err, f.reads)
		}
	}
}
