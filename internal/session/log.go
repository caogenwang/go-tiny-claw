package session

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"sync"
	"time"
)

// Log is the single-writer JSONL handle. Successful append means Write and Sync
// both succeeded. A partial/ambiguous write poisons the handle until reopen.
type Log struct {
	mu         sync.Mutex
	f          *os.File
	seq        int64
	path       string
	end        int64
	readSeq    int64
	readOffset int64
	writeErr   error
	closed     bool
	closeErr   error
}

// Create preserves the CLI's explicit create/truncate behavior.
func Create(path string) (*Log, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("创建事件日志失败: %w", err)
	}
	return &Log{f: f, path: path}, nil
}

// Open discards only an unconfirmed trailing fragment; complete corrupt records
// remain errors. Initial recovery scans once, not once per projection query.
func Open(path string) (*Log, error) {
	events, validEnd, err := readAll(path)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("打开事件日志失败: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if info.Size() != validEnd {
		if err := f.Truncate(validEnd); err != nil {
			f.Close()
			return nil, err
		}
		if err := f.Sync(); err != nil {
			f.Close()
			return nil, err
		}
	}
	if _, err := f.Seek(validEnd, io.SeekStart); err != nil {
		f.Close()
		return nil, err
	}
	return &Log{f: f, seq: int64(len(events)), path: path, end: validEnd}, nil
}

func (l *Log) Append(typ string, data any) (int64, error) {
	return l.appendExpected(nil, typ, data)
}

func (l *Log) checkLocked() error {
	if l.closed {
		return ErrClosed
	}
	if l.writeErr != nil {
		return l.writeErr
	}
	info, err := l.f.Stat()
	if err != nil {
		return err
	}
	if info.Size() != l.end {
		return ErrConflict
	}
	return nil
}

func (l *Log) appendExpected(expected *int64, typ string, data any) (int64, error) {
	return l.appendContext(context.Background(), expected, typ, data)
}

func (l *Log) appendContext(ctx context.Context, expected *int64, typ string, data any) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	payload, err := json.Marshal(data)
	if err != nil {
		return 0, fmt.Errorf("编码 %s 事件失败: %w", typ, err)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := l.checkLocked(); err != nil {
		return 0, err
	}
	if expected != nil && *expected != l.seq {
		return 0, ErrConflict
	}
	if l.seq == math.MaxInt64 {
		return 0, ErrCorrupt
	}
	ev := Event{Seq: l.seq + 1, Type: typ, TS: time.Now().UTC(), Data: payload}
	line, err := json.Marshal(ev)
	if err != nil {
		return 0, err
	}
	line = append(line, '\n')
	n, err := l.f.Write(line)
	if err == nil && n != len(line) {
		err = io.ErrShortWrite
	}
	if err != nil {
		l.writeErr = fmt.Errorf("写入 %s 事件失败: %w", typ, err)
		return 0, l.writeErr
	}
	if err := l.f.Sync(); err != nil {
		l.writeErr = fmt.Errorf("同步 %s 事件失败: %w", typ, err)
		return 0, l.writeErr
	}
	l.seq, l.end = ev.Seq, l.end+int64(len(line))
	return ev.Seq, nil
}

// readAfter reuses a sequential byte cursor. Backward reads rewind deliberately;
// ordinary delta reads do not re-read or decode the already consumed prefix.
func (l *Log) readAfter(ctx context.Context, after int64, limit int) ([]Event, error) {
	if after < 0 || limit < 1 {
		return nil, ErrInvalidRange
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := l.checkLocked(); err != nil {
		return nil, err
	}
	if after > l.seq {
		return nil, ErrInvalidRange
	}
	if after == l.seq {
		l.readSeq, l.readOffset = l.seq, l.end
		return nil, nil
	}
	seq, offset := l.readSeq, l.readOffset
	if after < seq {
		seq, offset = 0, 0
	}
	r := bufio.NewReader(io.NewSectionReader(l.f, offset, l.end-offset))
	var result []Event
	for seq < l.seq && len(result) < limit {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		line, err := r.ReadBytes('\n')
		if err != nil {
			return nil, fmt.Errorf("读取已确认事件失败: %w", err)
		}
		var ev Event
		if err := json.Unmarshal(line, &ev); err != nil {
			return nil, err
		}
		if ev.Seq != seq+1 {
			return nil, ErrCorrupt
		}
		seq++
		offset += int64(len(line))
		if seq > after {
			result = append(result, ev)
		}
	}
	l.readSeq, l.readOffset = seq, offset
	return result, nil
}

func (l *Log) Seq() int64   { l.mu.Lock(); defer l.mu.Unlock(); return l.seq }
func (l *Log) Path() string { return l.path }
func (l *Log) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.closed {
		l.closed = true
		l.closeErr = l.f.Close()
	}
	return l.closeErr
}

// Read is the standalone JSONL compatibility reader, not Session's hot path.
func Read(path string) ([]Event, error) { events, _, err := readAll(path); return events, err }

// Only an incomplete final line is ignored; complete corrupt lines are fatal.
func readAll(path string) ([]Event, int64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, fmt.Errorf("读取事件日志失败: %w", err)
	}
	return decodeLog(raw)
}

// DecodeLog reads a caller-confined JSONL snapshot without opening a writer or
// truncating the uncommitted tail.
func DecodeLog(raw []byte) ([]Event, error) {
	events, _, err := decodeLog(raw)
	return events, err
}

func decodeLog(raw []byte) ([]Event, int64, error) {
	var events []Event
	var offset int64
	for len(raw) > 0 {
		i := bytes.IndexByte(raw, '\n')
		if i < 0 {
			break
		}
		line := raw[:i]
		raw = raw[i+1:]
		var ev Event
		if err := json.Unmarshal(line, &ev); err != nil {
			return nil, 0, fmt.Errorf("第 %d 条事件无法解析: %w", len(events)+1, err)
		}
		if ev.Seq != int64(len(events))+1 {
			return nil, 0, fmt.Errorf("事件序号不连续：期望 %d，实际 %d", len(events)+1, ev.Seq)
		}
		events = append(events, ev)
		offset += int64(len(line)) + 1
	}
	return events, offset, nil
}
