package session

import (
	"context"
	"errors"
	"io"
	"os"
	"regexp"

	"github.com/caogenwang/go-tiny-claw/internal/platform/auth"
)

const MaxOutputBytes = 32 << 20

var outputName = regexp.MustCompile(`^output_0000(0[1-9]|[12][0-9]|3[0-2])\.txt$`)

func ValidOutputName(name string) bool { return outputName.MatchString(name) }

// ReadOutput returns detached bytes, never a capability, path or live file. The
// caller checks DB authority and the current grant, and limits concurrent bodies
// through the last network write. No allocator writer mutex is taken here.
func (a *TraceAllocator) ReadOutput(ctx context.Context, p auth.Principal, sid, rid, name string) ([]byte, error) {
	if !p.Valid() || !ValidSessionID(sid) || !ValidRunID(rid) || !ValidOutputName(name) {
		return nil, ErrNotFound
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if a.stopped.Load() || !a.outputGate.TryRLock() {
		return nil, ErrBusy
	}
	defer a.outputGate.RUnlock()
	if a.stopped.Load() {
		return nil, ErrBusy
	}
	value, ok := a.sealed.Load(rid)
	if !ok {
		return nil, ErrNotFound
	}
	r := value.(traceRecord)
	expires := r.SealedAt.Add(a.limits.Retention)
	if r.Owner != p || r.SessionID != sid || !a.now().Before(expires) {
		return nil, ErrNotFound
	}
	for _, file := range r.Files {
		if file.Name != name || file.Bytes > MaxOutputBytes {
			continue
		}
		if err := a.check(); err != nil {
			return nil, a.fail(err)
		}
		var raw []byte
		err := a.withOwnedTrace(r, func(_ traceRecord, _, _, payload, _ *os.Root) (err error) {
			raw, err = a.readOutput(payload, file)
			return err
		})
		if err != nil { // Local evidence or actual resource closure was not confirmed.
			return nil, a.fail(err)
		}
		if err := ctx.Err(); err != nil {
			return nil, err // A canceled read alone is not a resource fault.
		}
		if a.stopped.Load() {
			return nil, ErrBusy
		}
		if !a.now().Before(expires) {
			return nil, ErrNotFound
		}
		return raw, nil
	}
	return nil, ErrNotFound
}

func readTraceOutput(payload *os.Root, file traceFile) (raw []byte, err error) {
	f, err := OpenRegularRead(payload, file.Name)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !singleLink(info) || info.Mode().Perm()&0077 != 0 || info.Size() != file.Bytes {
		return nil, ErrReconcile
	}
	raw = make([]byte, file.Bytes)
	if _, err := io.ReadFull(f, raw); err != nil {
		return nil, err
	}
	var extra [1]byte
	if n, err := f.Read(extra[:]); n != 0 || err != io.EOF {
		return nil, ErrReconcile
	}
	return raw, nil
}
