package eventstream

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// StateFrame has no Seq or SSE id. Never pass a state version to the content
// cursor. JSON contains only a run.Snapshot or the fixed refresh instruction.
type StateFrame struct{ Event, JSON string }
type ReadState func(context.Context, auth.Principal, string, map[string]int64) ([]run.WindowRow, error)

type stateEntry struct {
	id      string
	version int64
	frame   StateFrame
}
type stateWindow struct {
	entries  []stateEntry
	versions map[string]int64
}
type stateResult struct {
	frames   []StateFrame
	versions map[string]int64
}
type statePull struct {
	reply    chan stateResult
	answered bool
}

func syncFrame(sid string) StateFrame { // sid was validated at subscription admission
	return StateFrame{"run_sync", `{"session_id":"` + sid + `","refresh_runs":true}`}
}

// NextState has an independent single pending pull per subscription. The
// transport must obtain/check its content cursor, send this lane's first sync
// before content, and reauthorize at delivery; registration alone never grants
// access. Canceling a pull does not acknowledge an undelivered version.
func (s *Subscription) NextState(ctx context.Context) ([]StateFrame, error) {
	g := s.g
	h := g.h
	h.mu.Lock()
	if s.err != nil {
		err := s.err
		h.mu.Unlock()
		return nil, err
	}
	if h.readState == nil {
		h.mu.Unlock()
		return nil, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		h.mu.Unlock()
		return nil, err
	}
	if s.statePull != nil {
		h.mu.Unlock()
		return nil, ErrBusy
	}
	if !s.stateSync {
		s.stateSync = true
		h.mu.Unlock()
		return []StateFrame{syncFrame(g.key.sid)}, nil
	}
	req := &statePull{reply: make(chan stateResult, 1)}
	s.statePull = req
	signal(g.stateDemand)
	h.mu.Unlock()
	var result stateResult
	select {
	case result = <-req.reply:
	case <-s.done:
	case <-ctx.Done():
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	s.statePull = nil
	if s.err != nil {
		return nil, s.err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.seen = result.versions
	return result.frames, nil
}

// Materialize a whole immutable window. Omitted data must match a cached
// version exactly; errors never produce partial state or advance any client.
func (g *group) readWindow(old stateWindow) (stateWindow, error) {
	select {
	case g.h.slots <- struct{}{}:
	case <-g.ctx.Done():
		return stateWindow{}, g.ctx.Err()
	}
	defer func() { <-g.h.slots }()
	if err := g.ctx.Err(); err != nil {
		return stateWindow{}, err
	}
	rows, err := g.h.readState(g.ctx, g.key.owner, g.key.sid, old.versions)
	if err != nil {
		return stateWindow{}, err
	}
	if len(rows) > run.LiveLimit+run.FinishedLimit {
		return stateWindow{}, session.ErrCorrupt
	}
	w := stateWindow{versions: make(map[string]int64, len(rows))}
	previous := make(map[string]stateEntry, len(old.entries))
	for _, e := range old.entries {
		previous[e.id] = e
	}
	for _, row := range rows {
		if row.Version <= 0 || !workspace.ValidRunID(row.ID) || w.versions[row.ID] != 0 || old.versions[row.ID] > row.Version {
			return stateWindow{}, session.ErrCorrupt
		}
		e := previous[row.ID]
		if row.Snapshot != nil {
			s := row.Snapshot
			if s.Validate() != nil || s.SessionID != g.key.sid || s.ID != row.ID || s.Version != strconv.FormatInt(row.Version, 10) {
				return stateWindow{}, session.ErrCorrupt
			}
			raw, err := json.Marshal(s)
			if err != nil {
				return stateWindow{}, err
			}
			e = stateEntry{row.ID, row.Version, StateFrame{"run_state", string(raw)}}
		} else if e.version != row.Version {
			return stateWindow{}, session.ErrCorrupt
		}
		w.entries = append(w.entries, e)
		w.versions[row.ID] = row.Version
	}
	return w, nil
}

func (g *group) wantsState() bool {
	g.h.mu.Lock()
	defer g.h.mu.Unlock()
	for s := range g.subs {
		if r := s.statePull; r != nil && !r.answered {
			return true
		}
	}
	return false
}

// When a previously visible member leaves the bounded window, ask for a list
// refresh rather than leave a slow reader displaying an obsolete active state.
func (g *group) answerState(w stateWindow) {
	g.h.mu.Lock()
	defer g.h.mu.Unlock()
	for s := range g.subs {
		r := s.statePull
		if r == nil || r.answered {
			continue
		}
		var frames []StateFrame
		for id := range s.seen {
			if _, ok := w.versions[id]; !ok {
				frames = append(frames, syncFrame(g.key.sid))
				break
			}
		}
		for _, e := range w.entries {
			if e.version > s.seen[e.id] {
				frames = append(frames, e.frame)
			}
		}
		if len(frames) == 0 {
			continue
		}
		r.answered = true
		r.reply <- stateResult{frames, w.versions}
	}
}

func (g *group) watchState() error {
	tick := time.NewTicker(pollInterval)
	defer tick.Stop()
	var refresh <-chan time.Time
	var window stateWindow
	dirty := true
	for g.ctx.Err() == nil {
		select {
		case <-g.ctx.Done():
			return ErrClosed
		case <-tick.C:
			dirty = true
		case <-refresh:
			refresh = nil
			dirty = true
		case <-g.stateHint:
			if refresh == nil {
				refresh = time.After(50 * time.Millisecond)
			}
			continue
		case <-g.stateDemand:
		}
		// After an invalidation, do not answer from stale state. Unlike immutable
		// content, membership/status can change without any new source event.
		if dirty {
			if !g.wantsState() {
				continue
			}
			next, err := g.readWindow(window)
			if err != nil {
				return err
			}
			window, dirty = next, false
		}
		g.answerState(window)
	}
	return ErrClosed
}
