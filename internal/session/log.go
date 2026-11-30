package session

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// Log 是一份只追加的事件日志。Append 在落盘并同步成功后才返回，
// 因此进程被杀不会丢掉已经确认的事件。
type Log struct {
	mu   sync.Mutex
	f    *os.File
	seq  int64
	path string
}

// Create 新建日志文件；已存在则清空。
func Create(path string) (*Log, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, fmt.Errorf("创建事件日志失败: %w", err)
	}
	return &Log{f: f, path: path}, nil
}

// Open 打开已有日志并定位到末尾。
// 进程在写一半时被杀会在文件尾留下半条记录，这里把它截掉：
// 一条从未确认的残片不应该让整个会话无法读取。
func Open(path string) (*Log, error) {
	events, validEnd, err := readAll(path)
	if err != nil {
		return nil, err
	}

	f, err := os.OpenFile(path, os.O_WRONLY, 0o644)
	if err != nil {
		return nil, fmt.Errorf("打开事件日志失败: %w", err)
	}

	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("读取事件日志大小失败: %w", err)
	}
	if info.Size() != validEnd {
		if err := f.Truncate(validEnd); err != nil {
			f.Close()
			return nil, fmt.Errorf("截断事件日志残留失败: %w", err)
		}
	}
	if _, err := f.Seek(validEnd, io.SeekStart); err != nil {
		f.Close()
		return nil, fmt.Errorf("定位事件日志末尾失败: %w", err)
	}

	return &Log{f: f, seq: int64(len(events)), path: path}, nil
}

// Append 追加一条事件，返回它的序号。
func (l *Log) Append(typ string, data any) (int64, error) {
	payload, err := json.Marshal(data)
	if err != nil {
		return 0, fmt.Errorf("编码 %s 事件失败: %w", typ, err)
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	ev := Event{Seq: l.seq + 1, Type: typ, TS: time.Now().UTC(), Data: payload}
	line, err := json.Marshal(ev)
	if err != nil {
		return 0, fmt.Errorf("编码事件信封失败: %w", err)
	}
	line = append(line, '\n')

	if _, err := l.f.Write(line); err != nil {
		return 0, fmt.Errorf("写入 %s 事件失败: %w", typ, err)
	}
	if err := l.f.Sync(); err != nil {
		return 0, fmt.Errorf("同步 %s 事件失败: %w", typ, err)
	}

	l.seq = ev.Seq
	return ev.Seq, nil
}

// Seq 返回已写入的事件条数。
func (l *Log) Seq() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.seq
}

// Path 返回日志文件路径。
func (l *Log) Path() string { return l.path }

// Close 关闭日志文件。
func (l *Log) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.f.Close()
}

// Read 读出全部完整事件。
func Read(path string) ([]Event, error) {
	events, _, err := readAll(path)
	return events, err
}

// readAll 返回事件与最后一个完整事件的结束偏移。
// 只有文件末尾没有换行的那一段被当作残片丢弃；中间出现坏行说明文件真的坏了，直接报错。
func readAll(path string) ([]Event, int64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, fmt.Errorf("读取事件日志失败: %w", err)
	}

	var (
		events []Event
		offset int64
	)
	for len(raw) > 0 {
		i := bytes.IndexByte(raw, '\n')
		if i < 0 {
			break // 尾部残片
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
