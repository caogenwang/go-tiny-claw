package eventstream

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
	"github.com/caogenwang/go-tiny-claw/internal/platform/replay"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

const (
	maxGroups      = 16
	maxSubscribers = 64
	maxPerGroup    = 8
	maxReads       = 2
	scanLimit      = 32
	cacheBytes     = 512 << 10 // one encoded interval per live group
	pollInterval   = 2 * time.Second
)

var (
	ErrBusy   = errors.New("event stream capacity reached")
	ErrClosed = errors.New("event stream closed")
)

// ReadPage must check current corpus access, perform an owner-bound committed
// HistoryPage read, and honor ctx. Only its public projection may enter the hub.
type ReadPage func(context.Context, auth.Principal, string, int64, int) (replay.Page, bool, error)

type key struct {
	owner auth.Principal
	sid   string
}

type Hub struct {
	readState ReadState
	read      ReadPage
	slots     chan struct{}
	mu        sync.Mutex // membership, subscriptions and their outstanding requests; never database I/O
	groups    map[key]*group
	subs      int
	closed    bool
	done      chan struct{}
}

type group struct {
	h                      *Hub
	key                    key
	ctx                    context.Context
	cancel                 context.CancelFunc
	subs                   map[*Subscription]struct{}
	pending                []*request // FIFO among cursors that need a database read
	demand, hint           chan struct{}
	stateDemand, stateHint chan struct{}
}

type result struct {
	batch Batch
	err   error
}
type request struct {
	after int64
	first bool
	reply chan result
}

type Subscription struct {
	g         *group
	after     int64
	checked   bool
	pull      *request
	stateSync bool
	statePull *statePull
	seen      map[string]int64
	done      chan struct{}
	err       error
}

func New(read ReadPage) *Hub {
	if read == nil {
		panic("nil authorized page reader")
	}
	return &Hub{read: read, slots: make(chan struct{}, maxReads), groups: make(map[key]*group), done: make(chan struct{})}
}

// NewWithState adds a state lane sharing content membership and the DB slot limit.
func NewWithState(read ReadPage, state ReadState) *Hub {
	if state == nil {
		panic("nil authorized state reader")
	}
	h := New(read)
	h.readState = state
	return h
}

// Subscribe registers interest BEFORE the first high-water read. The caller
// must already have authenticated and authorized this session and must Close
// the subscription on disconnect. Admission alone is not cursor validation.
func (h *Hub) Subscribe(p auth.Principal, sid string, after int64) (*Subscription, error) {
	if !p.Valid() || !workspace.ValidSessionID(sid) {
		return nil, workspace.ErrNotFound
	}
	if after < 0 {
		return nil, session.ErrInvalidRange
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, ErrClosed
	}
	k := key{p, sid}
	g := h.groups[k]
	if h.subs >= maxSubscribers || g == nil && len(h.groups) >= maxGroups || g != nil && (len(g.subs) >= maxPerGroup || g.ctx.Err() != nil) {
		return nil, ErrBusy
	}
	if g == nil {
		ctx, cancel := context.WithCancel(context.Background())
		g = &group{h: h, key: k, ctx: ctx, cancel: cancel, subs: make(map[*Subscription]struct{}), demand: make(chan struct{}, 1), hint: make(chan struct{}, 1)}
		if h.readState != nil {
			g.stateHint = make(chan struct{}, 1)
			g.stateDemand = make(chan struct{}, 1)
		}
		h.groups[k] = g
		go g.run()
	}
	s := &Subscription{g: g, after: after, done: make(chan struct{})}
	g.subs[s] = struct{}{}
	h.subs++
	return s, nil
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Wake contains no payload, cannot create a group, and never waits for a
// database read or subscriber. A notification is not evidence of a commit.
func (h *Hub) Wake(sid string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for k, g := range h.groups {
		if k.sid == sid {
			signal(g.hint)
			signal(g.stateHint)
		}
	}
}

// WakeAll is for completed LISTEN (including re-LISTEN) only. There may have
// been commits while disconnected. Do not create groups or trust a cursor.
func (h *Hub) WakeAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, g := range h.groups {
		signal(g.hint)
		signal(g.stateHint)
	}
}

// Next returns an immutable suffix for a single consumer. Its first call may
// return an empty batch confirming an idle cursor; subsequent calls wait for
// progress. The caller must recheck identity/grant before writing (even on a
// cache hit); reconnect from the client's last received id, not this cursor.
func (s *Subscription) Next(ctx context.Context) (Batch, error) {
	g := s.g
	h := g.h
	h.mu.Lock()
	if s.err != nil {
		err := s.err
		h.mu.Unlock()
		return Batch{}, err
	}
	if s.pull != nil {
		h.mu.Unlock()
		return Batch{}, ErrBusy
	}
	if err := ctx.Err(); err != nil {
		h.mu.Unlock()
		return Batch{}, err
	}
	r := &request{after: s.after, first: !s.checked, reply: make(chan result, 1)}
	s.pull = r
	g.pending = append(g.pending, r)
	signal(g.demand)
	h.mu.Unlock()
	var out result
	select {
	case out = <-r.reply:
	case <-s.done:
	case <-ctx.Done():
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	s.removePullLocked()
	if s.err != nil {
		return Batch{}, s.err
	}
	if err := ctx.Err(); err != nil {
		return Batch{}, err
	}
	if out.err == nil {
		s.checked = true
		if n := out.batch.Len(); n > 0 {
			s.after = out.batch.Frame(n - 1).Seq
		}
	}
	return out.batch, out.err
}

func (s *Subscription) removePullLocked() {
	g := s.g
	if i := slices.Index(g.pending, s.pull); i >= 0 {
		g.pending = slices.Delete(g.pending, i, i+1)
	}
	s.pull = nil
}

// closeLocked removes interest without waiting on a slow reader or writer.
func (s *Subscription) closeLocked(err error) {
	if s.err != nil {
		return
	}
	s.err = err
	s.removePullLocked()
	close(s.done)
	delete(s.g.subs, s)
	s.g.h.subs--
	if len(s.g.subs) == 0 {
		s.g.cancel()
	}
}

func (s *Subscription) Close() {
	s.g.h.mu.Lock()
	defer s.g.h.mu.Unlock()
	s.closeLocked(ErrClosed)
}

// Close stops admission and cancels all reads. The returned channel closes
// only after the workers actually return, not merely when canceled.
func (h *Hub) Close() <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.closed {
		h.closed = true
		for _, g := range h.groups {
			for s := range g.subs {
				s.closeLocked(ErrClosed)
			}
		}
		if len(h.groups) == 0 {
			close(h.done)
		}
	}
	return h.done
}

func (g *group) stop(err error) {
	g.h.mu.Lock()
	defer g.h.mu.Unlock()
	for s := range g.subs {
		s.closeLocked(err)
	}
}

// Keep the key registered until BOTH lanes have joined their reads.
func (g *group) run() {
	var done chan struct{}
	if g.h.readState != nil {
		done = make(chan struct{})
		go func() { defer close(done); g.stop(g.watchState()) }()
	}
	g.stop(g.watchContent())
	if done != nil {
		<-done
	}
	h := g.h
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.groups, g.key)
	if h.closed && len(h.groups) == 0 {
		close(h.done)
	}
}
