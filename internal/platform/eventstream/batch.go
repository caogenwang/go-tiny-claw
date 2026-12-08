// Package eventstream shares committed, publicly projected content reads. It
// neither authenticates HTTP clients nor writes to them.
package eventstream

import (
	"encoding/json"
	"sort"
	"strconv"

	"github.com/caogenwang/go-tiny-claw/internal/platform/replay"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// Frame is immutable. JSON is a single line built from the history projection,
// never raw kernel Event.Data. The writer supplies the session-bound SSE id.
type Frame struct {
	Seq         int64
	Event, JSON string
}

type Batch struct{ frames []Frame }

func (b Batch) Len() int          { return len(b.frames) }
func (b Batch) Frame(i int) Frame { return b.frames[i] }

type interval struct {
	after, next int64
	park        bool // at head or an unconfirmed session/end
	batch       Batch
	bytes       int
}

func (v interval) suffix(after int64) Batch {
	i := sort.Search(v.batch.Len(), func(i int) bool { return v.batch.Frame(i).Seq > after })
	return Batch{v.batch.frames[i:]}
}

func sequence(s string) (int64, bool) {
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil && n >= 0 && strconv.FormatInt(n, 10) == s
}

func encode(after int64, p replay.Page, waiting bool) (interval, error) {
	next, nOK := sequence(p.NextSeq)
	head, hOK := sequence(p.HighWaterSeq)
	if !nOK || !hOK || head < 1 || next < after || next > head || next-after > scanLimit || p.HasMore != (next < head) || waiting && !p.HasMore || p.HasMore && next == after && !waiting {
		return interval{}, session.ErrCorrupt
	}
	v := interval{after: after, next: next, park: waiting || !p.HasMore}
	last := after
	for _, e := range p.Items {
		seq, ok := sequence(e.Seq)
		if !ok || seq <= last || seq > next {
			return interval{}, session.ErrCorrupt
		}
		b, err := json.Marshal(e)
		if err != nil {
			return interval{}, err
		}
		v.batch.frames = append(v.batch.frames, Frame{seq, "content", string(b)})
		v.bytes += len(b)
		last = seq
	}
	if last < next {
		s := `{"next_seq":"` + p.NextSeq + `"}`
		v.batch.frames = append(v.batch.frames, Frame{next, "checkpoint", s})
		v.bytes += len(s)
	}
	return v, nil
}
