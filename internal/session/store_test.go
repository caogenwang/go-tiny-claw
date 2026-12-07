package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

// An in-test adapter only: this is not a second Web database backend.
type fixtureStore struct {
	mu                              sync.Mutex
	events                          []Event
	closed                          bool
	closes, reads, decoded, appends int
	readErr, appendErr, closeErr    error
	commitOnError                   bool
	ackDelta                        int64
	headOverride                    *int64
	readMode                        string
}

func (f *fixtureStore) Head(ctx context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if f.closed {
		return 0, ErrClosed
	}
	if f.headOverride != nil {
		return *f.headOverride, nil
	}
	return int64(len(f.events)), nil
}
func (f *fixtureStore) ReadAfter(ctx context.Context, after int64, limit int) ([]Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f.closed {
		return nil, ErrClosed
	}
	if after < 0 || after > int64(len(f.events)) || limit < 1 {
		return nil, ErrInvalidRange
	}
	f.reads++
	if f.readErr != nil {
		return nil, f.readErr
	}
	end := len(f.events)
	if end-int(after) > limit {
		end = int(after) + limit
	}
	out := f.events[int(after):end]
	f.decoded += len(out)
	switch f.readMode {
	case "empty":
		return nil, nil
	case "gap":
		out = cloneEvents(out)
		if len(out) > 0 {
			out[0].Seq++
		}
	case "oversized":
		out = append(cloneEvents(out), Event{})
	}
	return out, nil
}
func (f *fixtureStore) Append(ctx context.Context, expected int64, typ string, data any) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if f.closed {
		return 0, ErrClosed
	}
	f.appends++
	if expected != int64(len(f.events)) {
		return 0, ErrConflict
	}
	if f.appendErr != nil && !f.commitOnError {
		return 0, f.appendErr
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return 0, err
	}
	seq := expected + 1
	f.events = append(f.events, Event{Seq: seq, Type: typ, TS: time.Now().UTC(), Data: raw})
	if f.appendErr != nil {
		return 0, f.appendErr
	}
	return seq + f.ackDelta, nil
}
func (f *fixtureStore) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.closed {
		f.closed = true
		f.closes++
	}
	return f.closeErr
}
func fixtureSession(t *testing.T) (*Session, *fixtureStore) {
	t.Helper()
	f := &fixtureStore{}
	s, err := StartWithStore(context.Background(), f, "fixture", ".", "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, f
}
func requireOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestStoreContract(t *testing.T) {
	for _, backend := range []string{"jsonl", "fixture"} {
		t.Run(backend, func(t *testing.T) {
			var f Store = &fixtureStore{}
			if backend == "jsonl" {
				var err error
				f, err = CreateFileStore(filepath.Join(t.TempDir(), "events.jsonl"))
				requireOK(t, err)
			}
			t.Cleanup(func() { _ = f.Close() })
			ctx := context.Background()
			head, err := f.Head(ctx)
			requireOK(t, err)
			if head != 0 {
				t.Fatal(head)
			}
			for i := int64(0); i < 3; i++ {
				seq, err := f.Append(ctx, i, TypeUserMessage, UserMessage{Content: fmt.Sprint(i)})
				requireOK(t, err)
				if seq != i+1 {
					t.Fatal(seq)
				}
			}
			if _, err := f.Append(ctx, 1, TypeUserMessage, UserMessage{}); !errors.Is(err, ErrConflict) {
				t.Fatal(err)
			}
			out, err := f.ReadAfter(ctx, 1, 1)
			requireOK(t, err)
			if len(out) != 1 || out[0].Seq != 2 {
				t.Fatal(out)
			}
			out, err = f.ReadAfter(ctx, 0, 1000)
			requireOK(t, err)
			if len(out) != 3 {
				t.Fatal(len(out))
			}
			out, err = f.ReadAfter(ctx, 3, 1)
			requireOK(t, err)
			if len(out) != 0 {
				t.Fatal(out)
			}
			for _, r := range [][2]int64{{-1, 1}, {4, 1}, {0, 0}, {0, -1}} {
				if _, err := f.ReadAfter(ctx, r[0], int(r[1])); !errors.Is(err, ErrInvalidRange) {
					t.Fatal(r, err)
				}
			}
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			if _, err := f.Head(canceled); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			if _, err := f.ReadAfter(canceled, 0, 1); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			if _, err := f.Append(canceled, 3, TypeUserMessage, UserMessage{}); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			requireOK(t, f.Close())
			requireOK(t, f.Close())
			if _, err := f.Head(ctx); !errors.Is(err, ErrClosed) || !errors.Is(err, os.ErrClosed) {
				t.Fatal(err)
			}
			if _, err := f.ReadAfter(ctx, 0, 1); !errors.Is(err, ErrClosed) || !errors.Is(err, os.ErrClosed) {
				t.Fatal(err)
			}
			if _, err := f.Append(ctx, 3, TypeUserMessage, UserMessage{}); !errors.Is(err, ErrClosed) || !errors.Is(err, os.ErrClosed) {
				t.Fatal(err)
			}
		})
	}
}

func TestFileStoreCursorAndRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	f, err := CreateFileStore(path)
	requireOK(t, err)
	ctx := context.Background()
	for i := int64(0); i < 3; i++ {
		_, err = f.Append(ctx, i, TypeTurnStart, TurnStart{Turn: int(i) + 1})
		requireOK(t, err)
	}
	_, err = f.ReadAfter(ctx, 0, 2)
	requireOK(t, err)
	offset := f.log.readOffset
	_, err = f.ReadAfter(ctx, 2, 1)
	requireOK(t, err)
	if f.log.readSeq != 3 || f.log.readOffset <= offset {
		t.Fatal("delta read did not advance cursor")
	}
	_, err = f.ReadAfter(ctx, 0, 1)
	requireOK(t, err)
	if f.log.readSeq != 1 {
		t.Fatal("backward read did not rewind")
	}
	requireOK(t, f.Close())
	tail, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	requireOK(t, err)
	_, err = tail.WriteString(`{"seq":4`)
	requireOK(t, err)
	requireOK(t, tail.Close())
	f, err = OpenFileStore(path)
	requireOK(t, err)
	defer f.Close()
	head, err := f.Head(ctx)
	requireOK(t, err)
	if head != 3 {
		t.Fatal(head)
	}
	seq, err := f.Append(ctx, head, TypeTurnStart, TurnStart{Turn: 4})
	requireOK(t, err)
	if seq != 4 {
		t.Fatal(seq)
	}
	got, err := f.ReadAfter(ctx, 0, 10)
	requireOK(t, err)
	want, err := Read(path)
	requireOK(t, err)
	if !reflect.DeepEqual(got, want) {
		t.Fatal("file incremental and compatibility readers differ")
	}
}

func TestFileStoreWriteFailurePoisonsHandle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	f, err := CreateFileStore(path)
	requireOK(t, err)
	// A read-only replacement descriptor makes Write fail after Stat succeeds.
	requireOK(t, f.log.f.Close())
	f.log.f, err = os.Open(path)
	requireOK(t, err)
	_, first := f.Append(context.Background(), 0, TypeUserMessage, UserMessage{})
	if first == nil || f.log.writeErr == nil {
		t.Fatal("write failure was not retained")
	}
	requireOK(t, f.log.f.Close())
	f.log.f, err = os.OpenFile(path, os.O_RDWR, 0o600)
	requireOK(t, err)
	_, second := f.Append(context.Background(), 0, TypeUserMessage, UserMessage{})
	if second != first {
		t.Fatal("poisoned handle retried after descriptor recovery")
	}
	requireOK(t, f.Close())
}

func TestStoreConcurrentExpectedSequence(t *testing.T) {
	f, err := CreateFileStore(filepath.Join(t.TempDir(), "events.jsonl"))
	requireOK(t, err)
	defer f.Close()
	var wg sync.WaitGroup
	results := make(chan error, 32)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := f.Append(context.Background(), 0, TypeUserMessage, UserMessage{})
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	wins := 0
	for err := range results {
		if err == nil {
			wins++
		} else if !errors.Is(err, ErrConflict) {
			t.Fatal(err)
		}
	}
	if wins != 1 {
		t.Fatal(wins)
	}
}

func TestProjectionDeltaAndRebuild(t *testing.T) {
	s, f := fixtureSession(t)
	requireOK(t, s.AppendSystemPrompt("system"))
	requireOK(t, s.AppendTurnStart(7))
	requireOK(t, s.AppendUserMessage("question"))
	requireOK(t, s.AppendAssistantMessage(schema.Message{Content: "answer", Usage: &schema.Usage{PromptTokens: 3, CompletionTokens: 4}}, PhaseAction))
	_, err := s.AppendSessionEnd(ReasonModelStopped)
	requireOK(t, err)
	beforeReads, beforeDecoded := f.reads, f.decoded
	for i := 0; i < 100; i++ {
		turn, err := s.LastTurn()
		requireOK(t, err)
		if turn != 7 {
			t.Fatal(turn)
		}
		prompt, err := s.LastSystemPrompt()
		requireOK(t, err)
		if prompt != "system" {
			t.Fatal(prompt)
		}
		u, err := s.Usage()
		requireOK(t, err)
		if u != (Usage{3, 4}) {
			t.Fatal(u)
		}
		_, err = s.Messages(DeriveOptions{IncludeSystemPrompt: true})
		requireOK(t, err)
	}
	if f.reads != beforeReads || f.decoded != beforeDecoded {
		t.Fatal("unchanged prefix was re-read")
	}
	// External committed additions are discovered from head, without old reads.
	head, err := f.Head(context.Background())
	requireOK(t, err)
	_, err = f.Append(context.Background(), head, TypeTurnStart, TurnStart{Turn: 8})
	requireOK(t, err)
	turn, err := s.LastTurn()
	requireOK(t, err)
	if turn != 8 || f.decoded != beforeDecoded+1 {
		t.Fatal(turn, f.decoded)
	}
	want, err := s.Events(context.Background())
	requireOK(t, err)
	want[0].Data[0] = 'X' // caller cannot corrupt retained events or metadata
	got, err := s.Events(context.Background())
	requireOK(t, err)
	if got[0].Data[0] == 'X' {
		t.Fatal("Data alias escaped")
	}
	s.InvalidateCache()
	rebuilt, err := s.Events(context.Background())
	requireOK(t, err)
	if !reflect.DeepEqual(rebuilt, got) {
		t.Fatal("cache rebuild changed prefix")
	}
	if s.Path() != "" {
		t.Fatal("fixture store acquired a path")
	}
}

func TestProjectionLimitsPreserveFullDerivation(t *testing.T) {
	for _, mode := range []string{"entries", "bytes"} {
		t.Run(mode, func(t *testing.T) {
			s, f := fixtureSession(t)
			requireOK(t, s.AppendUserMessage("initial"))
			if mode == "entries" {
				for i := 0; i < prefixMaxEvents; i++ {
					head := int64(len(f.events))
					_, err := f.Append(context.Background(), head, TypeTurnStart, TurnStart{Turn: i + 1})
					requireOK(t, err)
				}
			} else {
				requireOK(t, s.AppendUserMessage(strings.Repeat("x", prefixMaxBytes)))
			}
			got, err := s.Events(context.Background())
			requireOK(t, err)
			if !s.projection.uncached || s.projection.events != nil || s.projection.bytes != 0 {
				t.Fatal("oversized prefix retained")
			}
			want, err := DeriveMessages(f.events, DeriveOptions{})
			requireOK(t, err)
			msgs, err := s.Messages(DeriveOptions{})
			requireOK(t, err)
			if !reflect.DeepEqual(msgs, want) || len(got) != len(f.events) {
				t.Fatal("large history was replaced by a suffix")
			}
			reads := f.reads
			_, err = s.LastTurn()
			requireOK(t, err)
			_, err = s.Usage()
			requireOK(t, err)
			if f.reads != reads {
				t.Fatal("metadata re-read oversized history")
			}
			s.InvalidateCache()
			_, err = s.Messages(DeriveOptions{})
			requireOK(t, err)
		})
	}
}

func TestSessionAppendFailureRequiresReopen(t *testing.T) {
	for _, mode := range []string{"error", "ambiguous", "wrong_ack", "missing_ack"} {
		t.Run(mode, func(t *testing.T) {
			s, f := fixtureSession(t)
			failure := errors.New("storage failure")
			switch mode {
			case "error":
				f.appendErr = failure
			case "ambiguous":
				f.appendErr = failure
				f.commitOnError = true
			case "wrong_ack":
				f.ackDelta = 1
			case "missing_ack":
				f.ackDelta = -1
			}
			if err := s.AppendUserMessage("first"); err == nil {
				t.Fatal("failed append accepted")
			}
			calls := f.appends
			f.appendErr = nil
			f.ackDelta = 0
			s.InvalidateCache()
			if err := s.AppendUserMessage("retry"); err == nil || f.appends != calls {
				t.Fatal("failed writer retried")
			}
			fresh := &fixtureStore{events: cloneEvents(f.events)}
			reopened, err := OpenWithStore(context.Background(), fresh)
			requireOK(t, err)
			defer reopened.Close()
			requireOK(t, reopened.AppendUserMessage("new execution"))
		})
	}
}

func TestProjectionRejectsBrokenPrefixAndNeverReturnsStale(t *testing.T) {
	for _, mode := range []string{"empty", "gap", "oversized", "io", "backwards"} {
		t.Run(mode, func(t *testing.T) {
			s, f := fixtureSession(t)
			requireOK(t, s.AppendTurnStart(3))
			head := int64(len(f.events))
			_, err := f.Append(context.Background(), head, TypeTurnStart, TurnStart{Turn: 4})
			requireOK(t, err)
			f.readMode = mode
			if mode == "io" {
				f.readErr = errors.New("read failed")
			}
			if mode == "backwards" {
				n := int64(1)
				f.headOverride = &n
			}
			if _, err := s.LastTurn(); err == nil {
				t.Fatal("broken prefix returned old metadata as current")
			}
			if s.valid || len(s.projection.events) != 0 {
				t.Fatal("failed projection retained")
			}
			f.readMode = ""
			f.readErr = nil
			f.headOverride = nil
			turn, err := s.LastTurn()
			requireOK(t, err)
			if turn != 4 {
				t.Fatal(turn)
			}
		})
	}
}

func TestStoreConstructionOwnershipAndFormat(t *testing.T) {
	for _, mode := range []string{"empty_open", "occupied_start", "bad_format", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			closeErr := errors.New("close failed")
			f := &fixtureStore{closeErr: closeErr}
			ctx := context.Background()
			if mode == "occupied_start" || mode == "bad_format" {
				version := FormatVersion
				if mode == "bad_format" {
					version++
				}
				_, err := f.Append(ctx, 0, TypeSessionStart, SessionStart{FormatVersion: version})
				requireOK(t, err)
			}
			var err error
			if mode == "canceled" {
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				_, err = StartWithStore(canceled, f, "id", ".", "m")
			} else if mode == "occupied_start" {
				_, err = StartWithStore(ctx, f, "id", ".", "m")
			} else {
				_, err = OpenWithStore(ctx, f)
			}
			if err == nil || !errors.Is(err, closeErr) || f.closes != 1 {
				t.Fatal(err, f.closes)
			}
		})
	}
}

func TestSumUsageCheckedArithmetic(t *testing.T) {
	for _, usages := range [][]Usage{{{-1, 0}}, {{0, -1}}, {{math.MaxInt, 0}, {1, 0}}, {{0, math.MaxInt}, {0, 1}}, {{math.MaxInt, 1}}} {
		var ev events
		for _, u := range usages {
			u := u
			ev.add(TypeAssistantMessage, AssistantMessage{Phase: PhaseAction, Usage: &u})
		}
		if _, err := SumUsage(ev); err == nil {
			t.Fatal("invalid usage accepted", usages)
		}
		f := &fixtureStore{}
		_, err := f.Append(context.Background(), 0, TypeSessionStart, SessionStart{FormatVersion: FormatVersion})
		requireOK(t, err)
		for _, e := range ev {
			var d AssistantMessage
			requireOK(t, e.Decode(&d))
			_, err = f.Append(context.Background(), int64(len(f.events)), e.Type, d)
			requireOK(t, err)
		}
		if _, err := OpenWithStore(context.Background(), f); err == nil {
			t.Fatal("incremental usage differs from checked SumUsage")
		}
	}
	var ev events
	u := Usage{3, 4}
	ev.add(TypeAssistantMessage, AssistantMessage{Usage: &u})
	ev.add(TypeSessionEnd, SessionEnd{Usage: Usage{999, 999}})
	got, err := SumUsage(ev)
	requireOK(t, err)
	if got != u {
		t.Fatal(got)
	}
}

func TestStoreCompressionReplayAndReopen(t *testing.T) {
	for _, backend := range []string{"jsonl", "fixture"} {
		t.Run(backend, func(t *testing.T) {
			ctx := context.Background()
			var store Store = &fixtureStore{}
			path := filepath.Join(t.TempDir(), "history.jsonl")
			if backend == "jsonl" {
				f, err := CreateFileStore(path)
				requireOK(t, err)
				store = f
			}
			prefix := multiTurnEvents()
			for _, ev := range prefix {
				_, err := store.Append(ctx, ev.Seq-1, ev.Type, ev.Data)
				requireOK(t, err)
			}
			s, err := OpenWithStore(ctx, store)
			requireOK(t, err)
			defer s.Close()
			opts := DeriveOptions{IncludeSystemPrompt: true, MaxMessages: 3}
			before, err := s.Messages(opts)
			requireOK(t, err)
			want, err := DeriveMessages(prefix, opts)
			requireOK(t, err)
			if !reflect.DeepEqual(before, want) {
				t.Fatal("backend changed golden derivation")
			}
			msgs, compacted, err := s.CompactIfNeeded(ctx, opts, CompactPolicy{TriggerTokens: 1, RetainTurns: 1}, func(context.Context, []schema.Message) (string, error) { return "kept", nil }, nil)
			requireOK(t, err)
			if !compacted {
				t.Fatal("not compacted")
			}
			s.InvalidateCache()
			replay, err := s.Messages(opts)
			requireOK(t, err)
			if !reflect.DeepEqual(msgs, replay) {
				t.Fatal("compaction cache rebuild changed messages")
			}
			committed, err := s.Events(ctx)
			requireOK(t, err)
			requireOK(t, s.Close())
			if backend == "jsonl" {
				s, err = Resume(path)
			} else {
				s, err = OpenWithStore(ctx, &fixtureStore{events: cloneEvents(committed)})
			}
			requireOK(t, err)
			defer s.Close()
			replay, err = s.Messages(opts)
			requireOK(t, err)
			if !reflect.DeepEqual(msgs, replay) {
				t.Fatal("reopen changed compaction")
			}
			requireOK(t, s.AppendTurnStart(5))
			turn, err := s.LastTurn()
			requireOK(t, err)
			if turn != 5 {
				t.Fatal(turn)
			}
		})
	}
}

func TestCompactionRejectsChangedSummaryPrefix(t *testing.T) {
	f := &fixtureStore{events: cloneEvents(multiTurnEvents())}
	s, err := OpenWithStore(context.Background(), f)
	requireOK(t, err)
	defer s.Close()
	_, _, err = s.CompactIfNeeded(context.Background(), DeriveOptions{}, CompactPolicy{TriggerTokens: 1, RetainTurns: 1}, func(ctx context.Context, _ []schema.Message) (string, error) {
		_, err := f.Append(ctx, int64(len(f.events)), TypeUserMessage, UserMessage{Content: "external"})
		return "kept", err
	}, nil)
	if !errors.Is(err, ErrConflict) {
		t.Fatal("summary silently applied to changed prefix", err)
	}
	if f.events[len(f.events)-1].Type == TypeContextCompacted {
		t.Fatal("stale compaction committed")
	}
}

func TestCanceledReadDoesNotSkipFinalWrite(t *testing.T) {
	s, _ := fixtureSession(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Events(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	_, err := s.AppendSessionEnd(ReasonError)
	requireOK(t, err)
	got, err := s.Events(context.Background())
	requireOK(t, err)
	if got[len(got)-1].Type != TypeSessionEnd {
		t.Fatal("final record skipped")
	}
}

func TestSessionConcurrentAppendReadAndClose(t *testing.T) {
	s, _ := fixtureSession(t)
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if err := s.AppendUserMessage("x"); err != nil {
					errs <- err
					return
				}
				if _, err := s.Events(context.Background()); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	got, err := s.Events(context.Background())
	requireOK(t, err)
	if len(got) != 161 {
		t.Fatal(len(got))
	}
	for i, e := range got {
		if e.Seq != int64(i)+1 {
			t.Fatal(e.Seq)
		}
	}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _ = s.Close() }()
	}
	wg.Wait()
	if len(s.projection.events) != 0 {
		t.Fatal("Close retained cache")
	}
	if _, err := s.Events(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
}
