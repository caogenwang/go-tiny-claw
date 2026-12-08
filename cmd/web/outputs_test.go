package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
)

const outputPath = "/api/v1/runs/r_fixture001/artifacts/output_000001.txt"

type outputFixture struct {
	j              workspace.Journal
	read           func() ([]byte, error)
	dbErr          error
	reads, queries int
}

func (f *outputFixture) OutputAuthorization(_ context.Context, p auth.Principal, rid string) (workspace.Journal, error) {
	f.queries++
	if p != f.j.Owner || rid != "r_fixture001" {
		return workspace.Journal{}, workspace.ErrNotFound
	}
	return f.j, f.dbErr
}
func (f *outputFixture) ReadOutput(_ context.Context, p auth.Principal, sid, rid, name string) ([]byte, error) {
	f.reads++
	if p != f.j.Owner || sid != f.j.ID || rid != "r_fixture001" || name != "output_000001.txt" {
		return nil, workspace.ErrNotFound
	}
	return f.read()
}

func TestOutputDownloadHTTP(t *testing.T) {
	raw := []byte{'<', 0xff, 0, '\n'}
	p, cookie, csrf, do := runPlatform(t, nil)
	f := &outputFixture{j: workspace.Journal{ID: "s_fixture001", Owner: webOwner}, read: func() ([]byte, error) { return raw, nil }}
	p.outputs = &runOutputs{db: f, files: f, fault: func() { t.Fatal("unexpected allocator fault") }}
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"DELETE", outputPath, 405}, {"GET", outputPath + "?limit=1", 400}, {"GET", strings.Replace(outputPath, "r_fixture001", "", 1), 400}, {"GET", strings.Replace(outputPath, "output_000001.txt", "trace.json", 1), 404},
		{"GET", strings.Replace(outputPath, "output_000001.txt", "output_000033.txt", 1), 404}} {
		rec := do(tc.method, tc.path, "")
		assertAPIError(t, rec, tc.status)
	}
	noCookie := httptest.NewRecorder()
	p.ServeHTTP(noCookie, platformRequest("GET", outputPath, "", nil, ""))
	assertAPIError(t, noCookie, 401)
	if f.queries != 0 || f.reads != 0 {
		t.Fatal("invalid request reached DB or disk")
	}
	assertAPIError(t, do("GET", strings.Replace(outputPath, "r_fixture001", "r_foreign001", 1), ""), 404)
	f.dbErr = errors.New("private DB sentinel")
	rec := do("GET", outputPath, "")
	assertAPIError(t, rec, 503)
	if strings.Contains(rec.Body.String(), "sentinel") || f.reads != 0 {
		t.Fatal("DB error leaked or files read")
	}
	f.dbErr = nil
	r := platformRequest("GET", outputPath, "", cookie, csrf)
	r.Header.Set("Range", "bytes=1-2")
	w := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	p.ServeHTTP(w, r)
	h := w.Header()
	if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), raw) || h.Get("Content-Disposition") != `attachment; filename="output_000001.txt"` || h.Get("Cache-Control") != "no-store" || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Content-Length") != "4" || h.Get("Content-Type") != "application/octet-stream" || h.Get("Content-Range") != "" {
		t.Fatal("bad attachment", w.Code, h)
	}
	if len(w.deadlines) != 2 || w.deadlines[0].IsZero() || !w.deadlines[1].IsZero() {
		t.Fatal("write deadline not applied through flush")
	}
}

func TestOutputDownloadRechecksGrantAndStopsOnlyOnLocalFault(t *testing.T) {
	p, _, _, do := runPlatform(t, nil)
	hash := strings.Repeat("a", 64)
	corpus := workspace.Corpus{ID: "c_fixture001", Name: "fixture", Version: "v1", SHA256: hash, Directory: "fixture"}
	catalog, err := workspace.NewCatalog([]workspace.Corpus{corpus})
	if err != nil {
		t.Fatal(err)
	}
	f := &outputFixture{j: workspace.Journal{ID: "s_fixture001", Owner: webOwner, CorpusID: corpus.ID, CorpusVersion: "v1", CorpusSHA256: hash}}
	stopped := false
	p.outputs = &runOutputs{db: f, files: f, catalog: catalog, fault: func() { stopped = true }}
	assertAPIError(t, do("GET", outputPath, ""), 404)
	if err := catalog.SetReaders(corpus.ID, []auth.Principal{webOwner}); err != nil {
		t.Fatal(err)
	}
	f.j.CorpusSHA256 = strings.Repeat("b", 64)
	assertAPIError(t, do("GET", outputPath, ""), 409)
	if f.reads != 0 {
		t.Fatal("file read before grant check")
	}
	f.j.CorpusSHA256 = hash
	f.read = func() ([]byte, error) { return []byte("private file sentinel"), catalog.SetReaders(corpus.ID, nil) }
	rec := do("GET", outputPath, "")
	assertAPIError(t, rec, 404)
	if strings.Contains(rec.Body.String(), "sentinel") || f.reads != 1 {
		t.Fatal("revoked during read")
	}
	if err := catalog.SetReaders(corpus.ID, []auth.Principal{webOwner}); err != nil {
		t.Fatal(err)
	}
	f.read = func() ([]byte, error) { return nil, workspace.ErrNotFound }
	assertAPIError(t, do("GET", outputPath, ""), 404)
	if stopped {
		t.Fatal("ordinary denial stopped service")
	}
	f.read = func() ([]byte, error) {
		return nil, errors.Join(workspace.ErrTraceUnconfirmed, errors.New("private file sentinel"))
	}
	rec = do("GET", outputPath, "")
	assertAPIError(t, rec, 500)
	if !stopped || strings.Contains(rec.Body.String(), "sentinel") {
		t.Fatal("unconfirmed disk evidence mishandled")
	}
}

func TestOutputDownloadAdmissionHeldUntilFlush(t *testing.T) {
	p, cookie, csrf, do := runPlatform(t, nil)
	f := &outputFixture{j: workspace.Journal{ID: "s_fixture001", Owner: webOwner}, read: func() ([]byte, error) { return []byte("ok"), nil }}
	p.outputs = &runOutputs{db: f, files: f}
	flushing, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer close(resume)
	w := &deadlineWriter{ResponseRecorder: httptest.NewRecorder(), onFlush: func() { close(flushing); <-resume }}
	go func() { defer close(done); p.ServeHTTP(w, platformRequest("GET", outputPath, "", cookie, csrf)) }()
	select {
	case <-flushing:
	case <-time.After(3 * time.Second):
		t.Fatal("download did not flush")
	}
	rec := do("GET", outputPath, "")
	assertAPIError(t, rec, 429)
	if rec.Header().Get("Retry-After") == "" || f.queries != 1 {
		t.Fatal("queued instead of refusing tenant")
	}
	release, _ := p.outputs.reserve("second")
	if release == nil {
		t.Fatal("unrelated tenant blocked")
	}
	defer release()
	other, tenantFull := p.outputs.reserve("third")
	if other != nil || tenantFull {
		t.Fatal("global quota not enforced")
	}
	resume <- struct{}{}
	<-done
	again, _ := p.outputs.reserve(webOwner.TenantID)
	if again == nil {
		t.Fatal("slot leaked")
	}
	again()
}

func TestOutputDownloadWriteFailureAbortsAndReleasesSlot(t *testing.T) {
	p, cookie, csrf, _ := runPlatform(t, nil)
	f := &outputFixture{j: workspace.Journal{ID: "s_fixture001", Owner: webOwner}, read: func() ([]byte, error) { return []byte("ok"), nil }}
	p.outputs = &runOutputs{db: f, files: f}
	defer func() {
		if recover() != http.ErrAbortHandler {
			t.Fatal("failed write not aborted")
		}
		release, _ := p.outputs.reserve(webOwner.TenantID)
		if release == nil {
			t.Fatal("slot leaked")
		}
		release()
	}()
	p.ServeHTTP(&deadlineWriter{ResponseRecorder: httptest.NewRecorder(), writeErr: errors.New("client disconnected")}, platformRequest("GET", outputPath, "", cookie, csrf))
}
