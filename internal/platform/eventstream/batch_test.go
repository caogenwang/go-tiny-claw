package eventstream

import (
	"errors"
	"math"
	"testing"

	"github.com/caogenwang/go-tiny-claw/internal/platform/replay"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

func TestBatchInt64AndNoPartialOnInvalidPage(t *testing.T) {
	v, err := encode(math.MaxInt64-1, page(math.MaxInt64, math.MaxInt64), false)
	if err != nil || v.batch.Len() != 1 || v.batch.Frame(0) != (Frame{math.MaxInt64, "checkpoint", `{"next_seq":"9223372036854775807"}`}) {
		t.Fatal(v, err)
	}
	for _, tc := range []struct {
		p       replay.Page
		waiting bool
	}{
		{p: replay.Page{NextSeq: "01", HighWaterSeq: "1"}},
		{p: page(0, 1)},
		{p: page(2, 1)},
		{p: page(2, 2), waiting: true},
		{p: page(scanLimit+1, scanLimit+1)},
		{p: page(2, 2, event(1, "user/message", "ok"), event(3, "user/message", "bad"))},
	} {
		if v, err := encode(0, tc.p, tc.waiting); !errors.Is(err, session.ErrCorrupt) || v.batch.Len() != 0 {
			t.Fatal("usable partial interval", v, err)
		}
	}
}
