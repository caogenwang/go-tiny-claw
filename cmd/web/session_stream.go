package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/eventstream"
	"github.com/caogenwang/go-tiny-claw/internal/platform/replay"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// A network slot outlives even a failed hub group: retain it through the last
// write/flush and pull join. No waiting queue or per-principal maps to prune.
const (
	maxStreamConnections = 64
	streamsPerTenant     = 16
	streamsPerUser       = 8
)

type sessionStreams struct {
	previews *replyPreviews
	hub      *eventstream.Hub
	mu       sync.Mutex
	active   [maxStreamConnections]auth.Principal
}

func (s *sessionStreams) reserve(p auth.Principal) (release func(), quota bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	free, tenant, user := -1, 0, 0
	for i, owner := range s.active {
		switch {
		case owner.TenantID == p.TenantID:
			tenant++
			if owner == p {
				user++
			}
		case owner.TenantID == "":
			free = i
		}
	}
	if user >= streamsPerUser || tenant >= streamsPerTenant {
		return nil, true
	}
	if free < 0 {
		return nil, false
	}
	s.active[free] = p
	return func() {
		s.mu.Lock()
		s.active[free] = auth.Principal{}
		s.mu.Unlock()
	}, false
}

// Only these fixed, public errors may be sent before/after committing SSE.
func streamFailure(err error) (int, string, string) {
	switch {
	case errors.Is(err, auth.ErrUnauthenticated):
		return 401, "unauthenticated", "请先登录"
	case errors.Is(err, workspace.ErrNotFound):
		return 404, "not_found", "资源不存在或不可访问"
	case errors.Is(err, replay.ErrEvidenceExpired):
		return 410, "evidence_expired", "本轮原始记录已过期"
	case errors.Is(err, replay.ErrCursorAhead):
		return 400, "cursor_out_of_range", "事件游标超过当前会话高水位"
	case errors.Is(err, session.ErrCorrupt), errors.Is(err, workspace.ErrReconcile):
		return 500, "internal_error", "服务内部错误"
	default:
		return 503, "service_unavailable", "事件流暂不可用"
	}
}

func streamHTTPError(w http.ResponseWriter, err error) {
	status, code, message := streamFailure(err)
	if status == 503 {
		w.Header().Set("Retry-After", "1")
	}
	writeAPIError(w, status, code, message, nil)
}

func stateSSE(f eventstream.StateFrame) string {
	return "event: " + f.Event + "\ndata: " + f.JSON + "\n\n"
}

func (p *webPlatform) serveSessionStream(w http.ResponseWriter, r *http.Request, id auth.Identity, sid string) {
	ctx := r.Context()
	source, err := p.history.source(ctx, id.Principal, sid)
	if err != nil {
		streamHTTPError(w, err)
		return
	}
	release, quota := p.streams.reserve(id.Principal)
	if quota {
		w.Header().Set("Retry-After", "1")
		writeAPIError(w, 429, "quota_exceeded", "流连接额度已满", nil)
		return
	}
	if release == nil {
		unavailable(w)
		return
	}
	defer release()
	cursor := r.URL.Query().Get("after_seq")
	if _, seq, ok := strings.Cut(r.Header.Get("Last-Event-ID"), ":"); ok {
		cursor = seq
	}
	after, _ := strconv.ParseInt(cursor, 10, 64) // both syntaxes already validated
	if source.ArchivedHead != 0 {
		if after > source.ArchivedHead {
			streamHTTPError(w, replay.ErrCursorAhead)
		} else {
			streamHTTPError(w, replay.ErrEvidenceExpired)
		}
		return
	}
	sub, err := p.streams.hub.Subscribe(id.Principal, sid, after)
	if err != nil {
		streamHTTPError(w, err)
		return
	}
	defer sub.Close()
	check := func() error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if p.lifecycle != nil && p.lifecycle.ctx.Err() != nil {
			return eventstream.ErrClosed
		}
		// The owner-bound journal is immutable. Login sessions and catalog
		// grants are not; neither a cached batch nor an idle socket is a grant.
		current, err := p.auth.Authenticate(r)
		now := time.Now()
		if err != nil || current.Principal != id.Principal || current.CSRFToken != id.CSRFToken || !now.Before(id.ExpiresAt) || !now.Before(current.ExpiresAt) {
			return auth.ErrUnauthenticated
		}
		// An old cached batch cannot outlive the business evidence it projects.
		if source.Business {
			live, err := p.history.source(ctx, id.Principal, sid)
			if err != nil {
				return err
			}
			if live.ArchivedHead != 0 {
				return replay.ErrEvidenceExpired
			}
		}
		return p.history.grant(id.Principal, source)
	}
	first, err := sub.Next(ctx) // validates even the idle cursor; keep any first batch
	if e := check(); e != nil {
		streamHTTPError(w, e)
		return
	}
	if err != nil {
		streamHTTPError(w, err)
		return
	}
	initial, err := sub.NextState(ctx)
	if err != nil {
		streamHTTPError(w, err)
		return
	}
	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout)); err != nil {
		unavailable(w)
		return
	}
	if err := check(); err != nil {
		streamHTTPError(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	write := func(frame string) {
		if err := writeSSE(rc, w, frame); err != nil {
			// A partial frame cannot safely be followed by a stream_error.
			panic(http.ErrAbortHandler)
		}
	}
	write(stateSSE(initial[0])) // NextState's first result is exactly run_sync
	var reader previewReader
	if !source.Business {
		reader = previewReader{previews: p.streams.previews, key: previewKey{id.Principal, sid}}
	}
	err = deliverStream(ctx, sub, sid, first, check, write, id.ExpiresAt, &reader)
	if err != nil && ctx.Err() == nil && !errors.Is(err, eventstream.ErrClosed) {
		_, code, message := streamFailure(err)
		b, _ := json.Marshal(errorEnvelope{Error: apiError{Code: code, Message: message, RequestID: newRequestID()}})
		write("event: stream_error\ndata: " + string(b) + "\n\n")
	}
}

// Demand at most one batch per lane. Only the HTTP goroutine writes. A new
// pull begins only after this connection flushed the previous batch in that
// lane, and cancellation joins both pulls before releasing the socket slot.
type pulled[T any] struct {
	batch T
	err   error
}

func pull[T any](ctx context.Context, wg *sync.WaitGroup, next func(context.Context) (T, error)) <-chan pulled[T] {
	c := make(chan pulled[T], 1)
	wg.Go(func() { b, err := next(ctx); c <- pulled[T]{b, err} })
	return c
}

func deliverStream(parent context.Context, sub *eventstream.Subscription, sid string, first eventstream.Batch, check func() error, write func(string), expires time.Time, reader *previewReader) error {
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	var preview <-chan time.Time
	if reader.previews != nil {
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		preview = ticker.C
	}
	heartbeat := time.NewTicker(sseHeartbeat)
	defer heartbeat.Stop()
	verify := time.NewTicker(2 * time.Second)
	defer verify.Stop()
	expiry := time.NewTimer(time.Until(expires))
	defer expiry.Stop()
	state := pull(ctx, &wg, sub.NextState)
	var content <-chan pulled[eventstream.Batch]
	var states []eventstream.StateFrame
	batch, index := first, 0
	always := make(chan struct{})
	close(always)
	preferState := true
	for {
		if index == batch.Len() && content == nil {
			batch = eventstream.Batch{} // release flushed page while parked at head
			index = 0
			content = pull(ctx, &wg, sub.Next)
		}
		if len(states) == 0 && state == nil {
			state = pull(ctx, &wg, sub.NextState)
		}
		var emit <-chan struct{}
		if index < batch.Len() || len(states) > 0 {
			emit = always
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-expiry.C:
			return auth.ErrUnauthenticated
		case <-verify.C: // recheck even when there is no traffic
			if err := check(); err != nil {
				return err
			}
		case <-emit:
			if err := check(); err != nil {
				return err
			}
			// Interleave at frame boundaries when both lanes have data, not
			// after draining a whole (potentially slow) content page.
			if len(states) > 0 && (preferState || index == batch.Len()) {
				write(stateSSE(states[0]))
				states = states[1:]
				preferState = false
			} else {
				f := batch.Frame(index)
				write("event: " + f.Event + "\nid: " + sid + ":" + strconv.FormatInt(f.Seq, 10) + "\ndata: " + f.JSON + "\n\n")
				index++
				preferState = true
			}
		case <-preview:
			if frame := reader.next(); frame != "" {
				if err := check(); err != nil {
					return err
				}
				write(frame)
			}
		case <-heartbeat.C:
			if err := check(); err != nil {
				return err
			}
			write(": heartbeat\n\n")
		case out := <-content:
			if out.err != nil {
				return out.err
			}
			batch, index, content = out.batch, 0, nil
		case out := <-state:
			if out.err != nil {
				return out.err
			}
			states, state = out.batch, nil
		}
	}
}
