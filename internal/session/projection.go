package session

import (
	"context"
	"fmt"
	"math"
)

const (
	prefixMaxEvents = 2048
	prefixMaxBytes  = 4 << 20 // logical content, not a process RSS guarantee
)

// All fields are projections of the committed prefix. None is persisted.
type projection struct {
	start    SessionStart
	prompt   string
	turn     int
	usage    Usage
	events   []Event
	bytes    int
	uncached bool
}

func addUsage(a, b Usage) (Usage, error) {
	if a.PromptTokens < 0 || a.CompletionTokens < 0 || b.PromptTokens < 0 || b.CompletionTokens < 0 {
		return Usage{}, fmt.Errorf("用量不能为负数: %w", ErrCorrupt)
	}
	if b.PromptTokens > math.MaxInt-a.PromptTokens || b.CompletionTokens > math.MaxInt-a.CompletionTokens {
		return Usage{}, fmt.Errorf("累计用量溢出: %w", ErrCorrupt)
	}
	prompt, completion := a.PromptTokens+b.PromptTokens, a.CompletionTokens+b.CompletionTokens
	if completion > math.MaxInt-prompt {
		return Usage{}, fmt.Errorf("累计总 token 溢出: %w", ErrCorrupt)
	}
	return Usage{PromptTokens: prompt, CompletionTokens: completion}, nil
}

func (p *projection) apply(ev Event) error {
	if ev.Seq == 1 {
		if ev.Type != TypeSessionStart {
			return ErrCorrupt
		}
		if err := ev.Decode(&p.start); err != nil {
			return err
		}
		if p.start.FormatVersion != FormatVersion {
			return fmt.Errorf("会话格式版本 %d 与当前版本 %d 不兼容", p.start.FormatVersion, FormatVersion)
		}
	}
	switch ev.Type {
	case TypeSystemPrompt:
		var d SystemPrompt
		if err := ev.Decode(&d); err != nil {
			return err
		}
		p.prompt = d.Content
	case TypeTurnStart:
		var d TurnStart
		if err := ev.Decode(&d); err != nil {
			return err
		}
		if d.Turn > p.turn {
			p.turn = d.Turn
		}
	case TypeTurnEnd:
		var d TurnEnd
		if err := ev.Decode(&d); err != nil {
			return err
		}
		if err := d.checkVerification(); err != nil {
			return err
		}
		if d.Checkpoint != nil {
			if err := validateCheckpoint(*d.Checkpoint); err != nil {
				return err
			}
		}
	case TypeAssistantMessage:
		var d AssistantMessage
		if err := ev.Decode(&d); err != nil {
			return err
		}
		if d.Usage != nil {
			u, err := addUsage(p.usage, *d.Usage)
			if err != nil {
				return err
			}
			p.usage = u
		}
	}
	if !p.uncached {
		// Check by subtraction: even exceptionally large Data cannot overflow.
		remaining := prefixMaxBytes - p.bytes
		if len(p.events) >= prefixMaxEvents || remaining < 64 || len(ev.Type) > remaining-64 || len(ev.Data) > remaining-64-len(ev.Type) {
			p.events, p.bytes, p.uncached = nil, 0, true
		} else {
			ev.Data = append([]byte(nil), ev.Data...)
			p.events = append(p.events, ev)
			p.bytes += len(ev.Data) + len(ev.Type) + 64
		}
	}
	return nil
}

func (s *Session) invalidateLocked() {
	s.projection = projection{}
	s.valid = false
}

// InvalidateCache discards projections without changing authoritative history
// or clearing a failed writer. The next query reconstructs from committed seq 1.
func (s *Session) InvalidateCache() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.invalidateLocked()
}

// readPrefix fixes the snapshot head once. An adapter must never skip a seq,
// return uncommitted events, or claim a head it cannot subsequently read.
func (s *Session) readPrefix(ctx context.Context, after, head int64, visit func(Event) error) error {
	for after < head {
		if err := ctx.Err(); err != nil {
			return err
		}
		limit := readBatchSize
		if head-after < int64(limit) {
			limit = int(head - after)
		}
		events, err := s.store.ReadAfter(ctx, after, limit)
		if err != nil {
			return err
		}
		if len(events) == 0 || len(events) > limit {
			return ErrCorrupt
		}
		for _, ev := range events {
			if err := ctx.Err(); err != nil {
				return err
			}
			if ev.Seq != after+1 {
				return ErrCorrupt
			}
			if err := visit(ev); err != nil {
				return err
			}
			after = ev.Seq
		}
	}
	return nil
}

func (s *Session) syncLocked(ctx context.Context) error {
	if s.closed {
		return ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	head, err := s.store.Head(ctx)
	if err == nil && (head < 0 || head < s.seq) {
		err = ErrCorrupt
	}
	if err != nil {
		s.invalidateLocked()
		return err
	}
	if s.valid && head == s.seq {
		return nil
	}
	after := s.seq
	if !s.valid {
		after = 0
	}
	// Any partial update is discarded on failure, never returned as current.
	if err := s.readPrefix(ctx, after, head, s.projection.apply); err != nil {
		s.invalidateLocked()
		return err
	}
	s.seq, s.valid = head, true
	return nil
}

func cloneEvents(events []Event) []Event {
	if events == nil {
		return nil
	}
	out := make([]Event, len(events))
	for i, ev := range events {
		out[i] = ev
		out[i].Data = append([]byte(nil), ev.Data...)
	}
	return out
}

// Events returns an owned committed snapshot. Large histories are reconstructed
// for the caller, not retained in Session or silently replaced with a suffix.
func (s *Session) Events(ctx context.Context) ([]Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.syncLocked(ctx); err != nil {
		return nil, err
	}
	events, err := s.eventsLocked(ctx)
	if err == nil && !s.projection.uncached {
		events = cloneEvents(events)
	}
	return events, err
}

// Borrow cached data only while holding the session lock.
func (s *Session) eventsLocked(ctx context.Context) ([]Event, error) {
	if !s.projection.uncached {
		return s.projection.events, nil
	}
	var events []Event
	if err := s.readPrefix(ctx, 0, s.seq, func(ev Event) error {
		ev.Data = append([]byte(nil), ev.Data...)
		events = append(events, ev)
		return nil
	}); err != nil {
		s.invalidateLocked()
		return nil, err
	}
	return events, nil
}
