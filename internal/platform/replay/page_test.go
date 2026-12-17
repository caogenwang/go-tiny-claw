package replay

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

const sid = "s_demo0001"
const rid = "r_demo0001"

func row(seq int64, typ, raw string) Row {
	r := Row{Event: session.Event{Seq: seq, Type: typ, TS: time.Unix(1, 0), Data: json.RawMessage(raw)}, RunID: rid}
	if seq == 1 {
		r.RunID = ""
	}
	return r
}
func wire(t *testing.T, v any) string {
	t.Helper()
	b, e := json.Marshal(v)
	if e != nil {
		t.Fatal(e)
	}
	return string(b)
}
func TestFilteredPrefixAndInt64Checkpoint(t *testing.T) {
	rows := []Row{row(1, "session/start", `{"workdir":"secret"}`), row(2, "system/prompt", `{"content":"secret"}`), row(3, "assistant/message", `{"phase":"thinking","content":"secret"}`), row(4, "context/compacted", `{"summary":"secret"}`), row(5, "policy/decision", `{"reason":"secret"}`)}
	p, w, e := Scan(sid, 0, 9, 5, rows)
	if e != nil || w || wire(t, p) != `{"items":[{"seq":"3","ts":"1970-01-01T00:00:01Z","run_id":"r_demo0001","type":"assistant/message","data":{"content":"secret","phase":"thinking"}}],"next_seq":"5","high_water_seq":"9","has_more":true}` {
		t.Fatal(p, w, e)
	}
	p, w, e = Scan(sid, math.MaxInt64-1, math.MaxInt64, 500, []Row{row(math.MaxInt64, "future/private", `{}`)})
	if e != nil || w || p.HasMore || p.NextSeq != "9223372036854775807" {
		t.Fatal(p, w, e)
	}
}
func TestSafeFieldsOnly(t *testing.T) {
	cases := []struct{ typ, raw, want string }{
		{"user/message", `{"content":"你好","extra":"secret"}`, `{"content":"你好"}`},
		{"assistant/message", `{"phase":"thinking","content":"thought","usage":{"private":"secret"}}`, `{"content":"thought","phase":"thinking"}`},
		{"assistant/message", `{"phase":"action","content":"ok","usage":{"private":"secret"}}`, `{"content":"ok","phase":"action","tool_calls":[]}`},
		{"assistant/message", `{"phase":"action","content":"","tool_calls":[{"id":"call1","name":"secret","arguments":{"path":"secret"}}]}`, `{"content":"","phase":"action","tool_calls":[{"call_id":"call1","name":"unknown","status":"requested"}]}`},
		{"tool/result", `{"call_id":"call1","name":"read_file","is_error":false,"output":"secret","image":{"id":"secret"},"duration_ms":99}`, `{"call_id":"call1","error_kind":null,"name":"read_file","status":"succeeded"}`},
		{"tool/result", `{"call_id":"call1","name":"glob","is_error":true,"error_kind":"denied","output":"secret"}`, `{"call_id":"call1","error_kind":"denied","name":"glob","status":"failed"}`},
		{"assistant/error", `{"error_kind":"secret","error":"secret"}`, `{"error_kind":"internal","message":"模型调用失败"}`},
		{"turn/start", `{"turn":1,"private":"secret"}`, `{"turn":1}`}, {"turn/end", `{"turn":2,"reason":"continue","checkpoint":{"goal":"secret"},"verification":{"field":"secret"}}`, `{"reason":"continue","turn":2}`},
	}
	for _, tc := range cases {
		p, w, e := Scan(sid, 1, 2, 5, []Row{row(2, tc.typ, tc.raw)})
		if e != nil || w || len(p.Items) != 1 || wire(t, p.Items[0].Data) != tc.want || strings.Contains(wire(t, p), "secret") {
			t.Errorf("%s: %+v %v %v", tc.typ, p, w, e)
		}
	}
	for _, s := range []string{strings.Repeat("a", 256), "a/b", "a\nb"} {
		id := callID(s)
		if id == s || len(id) > 128 || callID(s) != id || callID(id) == id {
			t.Fatal("bad opaque ID")
		}
	}
}
func TestUnconfirmedEndIsABarrier(t *testing.T) {
	b, start, end := "1", "2", "3"
	now := time.Now()
	s := run.Snapshot{ID: rid, SessionID: sid, CreatedAt: now, StartedAt: &now, Version: "5", Status: run.Running, EventRange: run.EventRange{BeforeSeq: &b, StartSeq: &start, EndSeq: &end}, RecordedUsage: run.RecordedUsage{Completeness: "unknown"}}
	rows := []Row{row(2, "turn/end", `{"turn":1,"reason":"model_stopped"}`), row(3, "session/end", `{"reason":"model_stopped","usage":{"prompt_tokens":98765}}`)}
	rows[1].Run = &s
	for _, status := range []string{run.Running, run.CancelRequested} {
		s.Status = status
		p, w, e := Scan(sid, 1, 3, 5, rows)
		if e != nil || !w || !p.HasMore || p.NextSeq != "2" || len(p.Items) != 1 {
			t.Fatal(p, w, e)
		}
	}
	reason := "model_stopped"
	s.Status = run.Succeeded
	s.Reason = &reason
	s.FinishedAt = &now
	p, w, e := Scan(sid, 2, 3, 5, rows[1:])
	if e != nil || w || p.HasMore || p.NextSeq != "3" || len(p.Items) != 1 || strings.Contains(wire(t, p), "98765") || !strings.Contains(wire(t, p), `"completeness":"unknown"`) {
		t.Fatal(p, w, e)
	}
	p, w, e = Scan(sid, 3, 3, 5, nil)
	if e != nil || w || len(p.Items) != 0 {
		t.Fatal("duplicate end", p, w, e)
	}
	for _, change := range []func(*run.Snapshot){func(s *run.Snapshot) { s.SessionID = "s_demo0002" }, func(s *run.Snapshot) { s.ID = "r_demo0002" }, func(s *run.Snapshot) { wrong := "4"; s.EventRange.EndSeq = &wrong }} {
		other := s
		change(&other)
		rows[1].Run = &other
		p, _, e = Scan(sid, 1, 3, 5, rows)
		if !errors.Is(e, session.ErrCorrupt) || p.Items != nil {
			t.Fatal("bad ending accepted", p, e)
		}
	}
}
func TestInvalidRangeOrPublicDataYieldsNoCheckpoint(t *testing.T) {
	if _, _, e := Scan(sid, 4, 3, 5, nil); !errors.Is(e, ErrCursorAhead) {
		t.Fatal(e)
	}
	for _, r := range []Row{row(4, "turn/start", `{"turn":1}`), row(2, "assistant/message", `{"phase":"thinking","phase":"action","content":"secret"}`), row(2, "user/message", `{"Content":"secret"}`), row(2, "turn/end", `{"turn":1,"reason":"private"}`), row(2, "turn/start", `{"turn":9007199254740992}`), row(2, "tool/result", `{"call_id":"c","is_error":null}`)} {
		p, _, e := Scan(sid, 1, 2, 5, []Row{r})
		if !errors.Is(e, session.ErrCorrupt) || p.NextSeq != "" || p.Items != nil {
			t.Fatal(p, e)
		}
	}
	if _, _, e := Scan(sid, 0, 9, 5, []Row{row(1, "session/start", `{}`)}); !errors.Is(e, session.ErrCorrupt) {
		t.Fatal(e)
	}
}
