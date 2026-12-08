package eventstream

import (
	"errors"
	"slices"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/replay"
)

// One owner per active key. Only this goroutine holds the cache and parked
// cursors. The latter expire on every poll or (coalesced) notification, even
// when the wake arrives while the database snapshot is being read.
func (g *group) run() {
	err := ErrClosed
	defer func() { g.finish(err) }()
	tick := time.NewTicker(pollInterval)
	defer tick.Stop()
	var cached interval
	var parked []int64
	var refresh <-chan time.Time
	for g.ctx.Err() == nil {
		select {
		case <-g.ctx.Done():
			return
		case <-g.demand:
		case <-tick.C:
			parked = nil
		case <-refresh:
			refresh = nil
			parked = nil
		case <-g.hint:
			// A finalization storm must not turn a blocked end into a tight loop.
			if refresh == nil {
				refresh = time.After(50 * time.Millisecond)
			}
			continue
		}
		after, ok := g.pick(cached, parked)
		if !ok {
			continue
		}
		v, readErr := g.read(after)
		if readErr != nil && !errors.Is(readErr, replay.ErrCursorAhead) {
			err = readErr
			return
		}
		g.answer(after, v, readErr)
		// A coalesced demand may cover other cursors. Reconsider the FIFO
		// after each read without starving hint, poll, or cancellation.
		signal(g.demand)
		if readErr != nil { // an out-of-range cursor is local to its requester
			continue
		}
		if v.park && !slices.Contains(parked, v.next) {
			if len(parked) == maxPerGroup {
				parked = slices.Delete(parked, 0, 1)
			}
			parked = append(parked, v.next)
		}
		if v.next > after && v.bytes <= cacheBytes {
			cached = v
		}
	}
}

func (g *group) read(after int64) (interval, error) {
	select {
	case g.h.slots <- struct{}{}:
	case <-g.ctx.Done():
		return interval{}, g.ctx.Err()
	}
	defer func() { <-g.h.slots }()
	if err := g.ctx.Err(); err != nil {
		return interval{}, err
	}
	p, waiting, err := g.h.read(g.ctx, g.key.owner, g.key.sid, after, scanLimit)
	if err != nil {
		return interval{}, err
	}
	return encode(after, p, waiting)
}

// Answer from the bounded cache if possible; otherwise pick the oldest
// unparked request. Only outstanding pulls are considered. A writer that is
// blocked on the network queues nothing and holds no database slot.
func (g *group) pick(cache interval, parked []int64) (after int64, found bool) {
	g.h.mu.Lock()
	defer g.h.mu.Unlock()
	g.pending = slices.DeleteFunc(g.pending, func(r *request) bool {
		switch {
		case cache.after <= r.after && r.after < cache.next:
			r.reply <- result{batch: cache.suffix(r.after)}
			return true
		case slices.Contains(parked, r.after):
			if r.first {
				r.reply <- result{}
				return true
			}
		default:
			if !found {
				after, found = r.after, true
			}
		}
		return false
	})
	return after, found
}

// Include subscribers that arrived during the read and whose cursor is
// covered. This fast path also shares a large batch without caching it.
func (g *group) answer(after int64, v interval, err error) {
	g.h.mu.Lock()
	defer g.h.mu.Unlock()
	g.pending = slices.DeleteFunc(g.pending, func(r *request) bool {
		switch {
		case err != nil && r.after == after:
			r.reply <- result{err: err}
		case err != nil:
			return false
		case after <= r.after && r.after < v.next:
			r.reply <- result{batch: v.suffix(r.after)}
		case r.first && r.after == v.next && v.park:
			r.reply <- result{}
		default:
			return false
		}
		return true
	})
}
