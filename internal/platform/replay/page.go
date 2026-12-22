// Package replay projects committed kernel events for Web history and SSE.
// It does not authorize callers, read the database, or build model history.
package replay

import (
	"errors"
	"strconv"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

const MaxScan = 500

var ErrCursorAhead = errors.New("cursor beyond committed head")
var ErrEvidenceExpired = errors.New("business evidence expired")

// Row comes from an owner-bound read of this session, not HTTP input. For
// session/end only, Run must include usage derived from this run's interval
// when terminal. All rows, run snapshots and head must share one DB snapshot.
type Row struct {
	Event         session.Event
	RunID         string
	Run           *run.Snapshot
	BusinessStage run.BusinessStage // From the persisted Run, never inferred from content.
}

type PublicEvent struct {
	Seq   string    `json:"seq"`
	TS    time.Time `json:"ts"`
	RunID string    `json:"run_id"`
	Type  string    `json:"type"`
	Data  any       `json:"data"` // constructed exclusively from allowlisted fields
}

type Page struct {
	Items        []PublicEvent `json:"items"`
	NextSeq      string        `json:"next_seq"`
	HighWaterSeq string        `json:"high_water_seq"`
	HasMore      bool          `json:"has_more"`
}

// Scan expects exactly min(limit, head-after) contiguous source rows. Invalid
// or incomplete input never yields a usable partial page/checkpoint. Waiting
// is internal (not a wire field): await notification/backoff, don't busy-loop.
func Scan(sid string, after, head int64, limit int, rows []Row) (Page, bool, error) {
	return scan(sid, after, head, limit, rows, false)
}

// ScanBusiness uses the same cursor rules as chat, but requires a known stage
// for each Run row. Storage must choose it using the owned session's persisted
// kind from the same snapshot. Missing metadata must not fall back to chat.
func ScanBusiness(sid string, after, head int64, limit int, rows []Row) (Page, bool, error) {
	return scan(sid, after, head, limit, rows, true)
}

func scan(sid string, after, head int64, limit int, rows []Row, business bool) (page Page, waiting bool, err error) {
	if !workspace.ValidSessionID(sid) || after < 0 || limit < 1 || limit > MaxScan {
		return Page{}, false, session.ErrInvalidRange
	}
	if head < 1 {
		return Page{}, false, session.ErrCorrupt
	}
	if after > head {
		return Page{}, false, ErrCursorAhead
	}
	if int64(len(rows)) != min(int64(limit), head-after) {
		return Page{}, false, session.ErrCorrupt
	}
	next := after
	page.Items = make([]PublicEvent, 0, len(rows))
	for _, row := range rows {
		ev := row.Event
		if ev.Seq != next+1 || ev.TS.IsZero() || ev.Type == "" || (ev.Seq == 1) != (ev.Type == session.TypeSessionStart) || (ev.Seq == 1 && row.RunID != "") || (ev.Seq > 1 && !workspace.ValidRunID(row.RunID)) {
			return Page{}, false, session.ErrCorrupt
		}
		if ev.Seq == 1 || !business {
			if row.BusinessStage != 0 {
				return Page{}, false, session.ErrCorrupt
			}
		} else if row.BusinessStage != run.BusinessRoute && row.BusinessStage != run.BusinessReadOnly {
			return Page{}, false, session.ErrCorrupt
		}
		data, wait, err := project(sid, row)
		if err != nil {
			return Page{}, false, err
		}
		if wait {
			waiting = true
			break
		}
		next = ev.Seq // Includes hidden or as-yet unknown event types.
		if data != nil {
			page.Items = append(page.Items, PublicEvent{strconv.FormatInt(next, 10), ev.TS.UTC(), row.RunID, ev.Type, data})
		}
	}
	page.NextSeq, page.HighWaterSeq = strconv.FormatInt(next, 10), strconv.FormatInt(head, 10)
	page.HasMore = next < head
	return page, waiting, nil
}
