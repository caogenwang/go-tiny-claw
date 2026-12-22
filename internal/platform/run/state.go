package run

import (
	"errors"
	"math"
	"strconv"
	"time"
)

const (
	Queued          = "queued"
	Running         = "running"
	CancelRequested = "cancel_requested"
	Succeeded       = "succeeded"
	Failed          = "failed"
	Canceled        = "canceled"
	Interrupted     = "interrupted"
)

func Terminal(status string) bool {
	return status == Succeeded || status == Failed || status == Canceled || status == Interrupted
}

// CanTransition excludes no-ops; repeated cancel must not increment version.
func CanTransition(from, to string) bool {
	switch from {
	case Queued:
		return to == Running || to == Canceled
	case Running:
		return to == CancelRequested || to == Succeeded || to == Failed || to == Interrupted
	case CancelRequested:
		return to == Succeeded || to == Failed || to == Canceled || to == Interrupted
	default:
		return false
	}
}

type EventRange struct {
	BeforeSeq *string `json:"before_seq"`
	StartSeq  *string `json:"start_seq"`
	EndSeq    *string `json:"end_seq"`
}

// Snapshot is the public Run contract. It cannot carry prompt, paths, executor
// identity, credentials or internal error text.
type Snapshot struct {
	ID            string        `json:"id"`
	SessionID     string        `json:"session_id"`
	Version       string        `json:"version"`
	Status        string        `json:"status"`
	Reason        *string       `json:"reason"`
	CreatedAt     time.Time     `json:"created_at"`
	StartedAt     *time.Time    `json:"started_at"`
	FinishedAt    *time.Time    `json:"finished_at"`
	EventRange    EventRange    `json:"event_range"`
	RecordedUsage RecordedUsage `json:"recorded_usage"`
}

func decimal(s string) (int64, error) {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 1 || strconv.FormatInt(n, 10) != s {
		return 0, errors.New("invalid positive sequence")
	}
	return n, nil
}

func (s Snapshot) Validate() error {
	bad := errors.New("invalid run snapshot")
	if _, err := decimal(s.Version); err != nil || s.ID == "" || s.SessionID == "" || s.CreatedAt.IsZero() {
		return bad
	}
	r := s.EventRange
	var before int64
	if r.BeforeSeq != nil {
		var err error
		before, err = decimal(*r.BeforeSeq)
		if err != nil {
			return bad
		}
	}
	if (r.StartSeq == nil) != (r.EndSeq == nil) {
		return bad
	}
	if r.StartSeq != nil {
		start, e1 := decimal(*r.StartSeq)
		end, e2 := decimal(*r.EndSeq)
		if r.BeforeSeq == nil || e1 != nil || e2 != nil || before == math.MaxInt64 || start != before+1 || end < start {
			return bad
		}
	}
	if (r.BeforeSeq == nil) != (s.StartedAt == nil) {
		return bad
	}
	if s.StartedAt != nil && s.StartedAt.IsZero() {
		return bad
	}
	if s.Status == Queued && r.BeforeSeq != nil {
		return bad
	}
	if s.Status == Running || s.Status == CancelRequested {
		if r.BeforeSeq == nil {
			return bad
		}
	}
	if Terminal(s.Status) {
		if s.FinishedAt == nil || s.FinishedAt.IsZero() || s.Reason == nil {
			return bad
		}
		// The business expiry sweep is the only storage writer allowed to fail
		// a queued Run without claiming it. CanTransition remains unchanged.
		if r.BeforeSeq == nil && s.Status != Canceled && (s.Status != Failed || *s.Reason != "duration_budget") {
			return bad
		}
		switch s.Status {
		case Succeeded:
			if *s.Reason != "model_stopped" || r.EndSeq == nil {
				return bad
			}
		case Failed:
			switch *s.Reason {
			case "max_turns", "token_budget", "duration_budget", "budget", "execution_error":
			default:
				return bad
			}
		case Canceled:
			if *s.Reason != "user_canceled" {
				return bad
			}
		case Interrupted:
			if *s.Reason != "executor_lost" && *s.Reason != "persistence_unconfirmed" {
				return bad
			}
		}
	} else {
		if s.Status != Queued && s.Status != Running && s.Status != CancelRequested {
			return bad
		}
		if s.Reason != nil || s.FinishedAt != nil {
			return bad
		}
	}
	return s.RecordedUsage.Validate(r.StartSeq != nil)
}

func (u RecordedUsage) Validate(hasEvents bool) error {
	bad := errors.New("invalid recorded usage")
	switch u.Completeness {
	case "unknown":
		if u.PromptTokens != nil || u.CompletionTokens != nil {
			return bad
		}
	case "partial":
		if !hasEvents {
			return bad
		}
		if u.PromptTokens == nil || u.CompletionTokens == nil || *u.PromptTokens < 0 || *u.CompletionTokens < 0 || *u.PromptTokens > maxPublicTokens || *u.CompletionTokens > maxPublicTokens {
			return bad
		}
	default:
		return bad
	}
	return nil
}

// CumulativeLimit converts this run's finite allowance into the kernel's
// cumulative limit. A positive session ceiling, when supplied, is also enforced.
// It must never turn overflow or exhaustion into the kernel's "unlimited" zero.
func CumulativeLimit(baseline, allowance, sessionCeiling int) (int, error) {
	if baseline < 0 || allowance < 1 || sessionCeiling < 0 || allowance > math.MaxInt-baseline {
		return 0, errors.New("invalid or exhausted token budget")
	}
	limit := baseline + allowance
	if sessionCeiling > 0 {
		if baseline >= sessionCeiling {
			return 0, errors.New("session token budget exhausted")
		}
		if limit > sessionCeiling {
			limit = sessionCeiling
		}
	}
	return limit, nil
}
