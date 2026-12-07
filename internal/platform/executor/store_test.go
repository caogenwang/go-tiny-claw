package executor

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/session"
)

type overrideStore struct {
	session.Store
	head   func(context.Context) (int64, error)
	read   func(context.Context, int64, int) ([]session.Event, error)
	append func(context.Context, int64, string, any) (int64, error)
}

func (s *overrideStore) Head(ctx context.Context) (int64, error) {
	if s.head != nil {
		return s.head(ctx)
	}
	return s.Store.Head(ctx)
}
func (s *overrideStore) ReadAfter(ctx context.Context, after int64, limit int) ([]session.Event, error) {
	if s.read != nil {
		return s.read(ctx, after, limit)
	}
	return s.Store.ReadAfter(ctx, after, limit)
}
func (s *overrideStore) Append(ctx context.Context, before int64, typ string, data any) (int64, error) {
	if s.append != nil {
		return s.append(ctx, before, typ, data)
	}
	return s.Store.Append(ctx, before, typ, data)
}

func TestTrackedStoreCanceledReadVersusAmbiguousAppend(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var stopped atomic.Int32
	base := &storeFixture{}
	tracked := newTrackedStore(base, time.Second, func(error) { stopped.Add(1) })
	if _, err := tracked.Head(ctx); !errors.Is(err, context.Canceled) || stopped.Load() != 0 {
		t.Fatal("canceled non-started read poisoned store", err)
	}
	if _, err := tracked.Append(ctx, 0, session.TypeUserMessage, session.UserMessage{}); !errors.Is(err, context.Canceled) || stopped.Load() != 0 {
		t.Fatal("non-started append poisoned store", err)
	}
	base.failType, base.commitOnError = session.TypeUserMessage, true
	if _, err := tracked.Append(context.Background(), 0, session.TypeUserMessage, session.UserMessage{}); err == nil || tracked.Fault() == nil || stopped.Load() != 1 {
		t.Fatal("ambiguous commit not latched", err)
	}
	if _, err := tracked.Append(context.Background(), 0, session.TypeUserMessage, session.UserMessage{}); err == nil {
		t.Fatal("poisoned writer retried")
	}
	prefix, _ := base.prefix()
	if len(prefix) != 1 {
		t.Fatal("ambiguous commit retried", len(prefix))
	}
	if err := tracked.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestTrackedStoreOperationDeadlineAndConfirmedSequence(t *testing.T) {
	for _, mode := range []string{"deadline", "negative head", "read gap", "append ACK", "append overflow"} {
		t.Run(mode, func(t *testing.T) {
			s := &overrideStore{Store: &storeFixture{}}
			var stopped atomic.Int32
			tracked := newTrackedStore(s, 20*time.Millisecond, func(error) { stopped.Add(1) })
			var err error
			switch mode {
			case "deadline":
				s.head = func(ctx context.Context) (int64, error) { <-ctx.Done(); return 0, nil } // Late success must be rejected.
				_, err = tracked.Head(context.Background())
			case "negative head":
				s.head = func(context.Context) (int64, error) { return -1, nil }
				_, err = tracked.Head(context.Background())
			case "read gap":
				s.read = func(context.Context, int64, int) ([]session.Event, error) { return []session.Event{{Seq: 2}}, nil }
				_, err = tracked.ReadAfter(context.Background(), 0, 1)
			case "append ACK", "append overflow":
				s.append = func(context.Context, int64, string, any) (int64, error) { return 0, nil }
				before := int64(0)
				if mode == "append overflow" {
					before = math.MaxInt64
				}
				_, err = tracked.Append(context.Background(), before, session.TypeUserMessage, session.UserMessage{})
			}
			if err == nil || tracked.Fault() == nil || stopped.Load() != 1 {
				t.Fatal("persistence confirmation failure ignored", err)
			}
			if err := tracked.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
