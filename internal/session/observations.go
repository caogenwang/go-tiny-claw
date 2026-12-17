package session

import (
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

// Optional v1 evidence. No request bodies, tool arguments, paths or raw errors.
type Interval struct {
	Started    time.Time `json:"started_at"`
	Ended      time.Time `json:"ended_at"`
	DurationMS int64     `json:"duration_ms"`
}

type RunOutcome struct {
	Verification string `json:"verification,omitempty"`
	Checks       int    `json:"checks,omitempty"`
	Interval
	ID     string `json:"run_id"`
	Status string `json:"status"`
	Reason string `json:"finish_reason"`
}

type ModelObservation struct {
	Interval
	Turn        int                 `json:"turn"`
	Phase       string              `json:"phase"`
	Provider    string              `json:"provider"`
	Model       string              `json:"model"`
	Stream      bool                `json:"streaming"`
	Stop        string              `json:"stop"`
	Error       errkind.Kind        `json:"error_kind,omitempty"`
	Source      string              `json:"usage_source"`
	Tokens      *schema.TokenCounts `json:"usage,omitempty"`
	CachedInput *int                `json:"cached_input,omitempty"`
	CacheWrite  *int                `json:"cache_write,omitempty"`
}

type ToolObservation struct {
	Interval
	Turn     int          `json:"turn"`
	Ref      string       `json:"call_ref"`
	Name     string       `json:"name"`
	Status   string       `json:"status"`
	Error    errkind.Kind `json:"error_kind,omitempty"`
	Children *Calls       `json:"children,omitempty"`
	// Captured at dispatch, not inferred from an error or a later registry.
	EffectUnknown *bool `json:"effect_unknown,omitempty"`
}

type Calls struct {
	Models []ModelObservation `json:"model_calls"`
	Tools  []ToolObservation  `json:"tool_calls"`
}
