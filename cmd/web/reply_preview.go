package main

import (
	"encoding/json"
	"strconv"
	"strings"
	"sync"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
)

type previewKey struct {
	owner auth.Principal
	sid   string
}

type runningReply struct {
	runID string
	after int64
	text  strings.Builder
}

// A session executes at most one run at a time. Retain only its current action,
// bounded by the model response limit. There is no per-reader chunk queue.
type replyPreviews struct {
	mu     sync.Mutex
	active map[previewKey]*runningReply
}

func (p *replyPreviews) publish(owner auth.Principal, sid, rid string, after int64, text string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := previewKey{owner, sid}
	current := p.active[key]
	if text == "" {
		if current != nil && current.runID == rid {
			delete(p.active, key)
		}
		return
	}
	if current == nil || current.runID != rid || current.after != after {
		if p.active == nil {
			p.active = make(map[previewKey]*runningReply)
		}
		current = &runningReply{runID: rid, after: after}
		p.active[key] = current
	}
	current.text.WriteString(text)
}

type previewReader struct {
	previews *replyPreviews
	key      previewKey
	runID    string
	after    int64
	offset   int
}

// Called only by the connection's writer. Builder.String returns an immutable
// prefix, so encoding and network writes happen outside the producer lock.
func (r *previewReader) next() string {
	p := r.previews
	p.mu.Lock()
	current := p.active[r.key]
	if current == nil {
		p.mu.Unlock()
		return ""
	}
	text := current.text.String()
	p.mu.Unlock()
	reset := r.runID != current.runID || r.after != current.after
	if reset {
		r.runID, r.after, r.offset = current.runID, current.after, 0
	}
	if r.offset == len(text) {
		return ""
	}
	data, _ := json.Marshal(struct {
		SessionID string `json:"session_id"`
		RunID     string `json:"run_id"`
		After     string `json:"after_seq"`
		Reset     bool   `json:"reset"`
		Text      string `json:"text"`
	}{r.key.sid, r.runID, strconv.FormatInt(r.after, 10), reset, text[r.offset:]})
	r.offset = len(text)
	return "event: reply_delta\ndata: " + string(data) + "\n\n"
}
