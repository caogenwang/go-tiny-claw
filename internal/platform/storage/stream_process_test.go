//go:build linux || darwin

package storage

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
)

type processFrame struct{ event, id, data string }

func processNext(t *testing.T, r *bufio.Reader) processFrame {
	t.Helper()
	var f processFrame
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatal("incomplete process SSE frame", err)
		}
		if line == "\n" {
			if f.event == "" || !json.Valid([]byte(f.data)) {
				t.Fatal("bad process SSE frame")
			}
			return f
		}
		key, v, ok := strings.Cut(strings.TrimSuffix(line, "\n"), ": ")
		if !ok {
			t.Fatal("bad SSE field")
		}
		switch key {
		case "id":
			if v == "" {
				t.Fatal("empty id")
			}
			f.id = v
		case "event":
			f.event = v
		case "data":
			f.data = v
		default:
			t.Fatal("unknown SSE field")
		}
	}
}
func processStream(t *testing.T, p *outputProcess, sid, query, last string) (*bufio.Reader, func()) {
	t.Helper()
	r, err := http.NewRequest("GET", p.origin+"/api/v1/sessions/"+sid+"/stream"+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.AddCookie(p.cookie)
	if last != "" {
		r.Header.Set("Last-Event-ID", last)
	}
	resp, err := p.client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	closeBody := func() { resp.Body.Close() }
	t.Cleanup(closeBody)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatal("process stream refused", resp.StatusCode)
	}
	in := bufio.NewReader(resp.Body)
	sync := processNext(t, in)
	if sync != (processFrame{"run_sync", "", `{"session_id":"` + sid + `","refresh_runs":true}`}) {
		t.Fatal("wrong process first frame")
	}
	return in, closeBody
}
func checkProcessStreamCancel(t *testing.T, p *outputProcess, sid string, blocked <-chan struct{}) {
	t.Helper()
	base := "/api/v1/sessions/" + sid
	p.resourceID(t, base+"/runs", `{"prompt":"pause-for-state-test"}`, 202)
	select {
	case <-blocked:
	case <-time.After(6 * time.Second):
		t.Fatal("fixture model did not park")
	}
	queued := p.resourceID(t, base+"/runs", `{"prompt":"still queued"}`, 202)
	_, history := p.request(t, "GET", base+"/events", "", 200)
	var page struct {
		High string `json:"high_water_seq"`
	}
	if json.Unmarshal(history, &page) != nil || page.High == "" {
		t.Fatal("missing content head")
	}
	r, close := processStream(t, p, sid, "?after_seq="+page.High, "")
	defer close()
	waitState := func(status, version string) {
		t.Helper()
		for {
			f := processNext(t, r)
			var snap run.Snapshot
			if f.event != "run_state" || f.id != "" || json.Unmarshal([]byte(f.data), &snap) != nil || snap.Validate() != nil {
				t.Fatal("content moved during state-only transition")
			}
			if snap.ID == queued {
				if snap.Status != status || snap.Version != version {
					t.Fatal("wrong queued run version")
				}
				return
			}
		}
	}
	waitState("queued", "1")
	p.request(t, "POST", "/api/v1/runs/"+queued+"/cancel", "{}", 200)
	waitState("canceled", "2")
	_, after := p.request(t, "GET", base+"/events", "", 200)
	if !bytes.Equal(history, after) {
		t.Fatal("queue cancel changed durable content")
	}
}
func checkProcessStreamReplay(t *testing.T, p *outputProcess, sid string, history []byte) {
	t.Helper()
	var page struct{ Items []json.RawMessage }
	if json.Unmarshal(history, &page) != nil || len(page.Items) < 2 {
		t.Fatal("fixture needs multiple durable contents")
	}
	// Compare bytes with the authorized history, including the terminal event's run-scoped usage.
	check := func(r *bufio.Reader, want []byte) string {
		t.Helper()
		var row struct{ Seq string }
		if json.Unmarshal(want, &row) != nil || row.Seq == "" {
			t.Fatal("invalid history item")
		}
		for {
			f := processNext(t, r)
			if f.event == "run_state" && f.id == "" {
				continue
			}
			if f.event != "content" || f.id != sid+":"+row.Seq || !bytes.Equal([]byte(f.data), want) {
				t.Fatal("stream differs from durable history")
			}
			return f.id
		}
	}
	r, disconnect := processStream(t, p, sid, "?after_seq=1", "")
	id := check(r, page.Items[0])
	disconnect()
	r, disconnect = processStream(t, p, sid, "?after_seq=0", id)
	defer disconnect()
	for _, item := range page.Items[1:] {
		check(r, item)
	}
}
