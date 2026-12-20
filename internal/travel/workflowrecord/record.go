// Package workflowrecord contains the shared identity and receipt vocabulary
// for the local workflow demo. Domain packages own their transitions.
package workflowrecord

import (
	"errors"
	"time"
)

const (
	AwaitingConfirmation = "awaiting_confirmation"
	Confirmed            = "confirmed"
	Unknown              = "submission_unknown"
)

var (
	ErrActor   = errors.New("当前主体无权操作此 Mock 实例")
	ErrVersion = errors.New("实例、版本或快照标识不匹配")
	ErrState   = errors.New("当前状态不允许此操作")
	ErrReceipt = errors.New("Mock 回执与原提交意图不匹配")
	ErrPayload = errors.New("没有可确认的已核验业务快照")
)

type Ref struct {
	ID       string `json:"id"`
	Version  uint64 `json:"version"`
	Snapshot string `json:"snapshot"`
}

type Intent struct {
	ID  string `json:"id"`
	Ref Ref    `json:"ref"`
}

type Receipt struct {
	Intent Intent `json:"intent"`
	Number string `json:"number"`
}

type Audit struct {
	Action string    `json:"action"`
	At     time.Time `json:"at"`
	Ref    Ref       `json:"ref"`
}

type Meta struct {
	Owner   string   `json:"owner"`
	Ref     Ref      `json:"ref"`
	Status  string   `json:"status"`
	Intent  *Intent  `json:"intent,omitempty"`
	Receipt *Receipt `json:"receipt,omitempty"`
	Events  []Audit  `json:"events"`
}

func (m Meta) Check(actor string, ref Ref) error {
	if actor == "" || actor != m.Owner {
		return ErrActor
	}
	if ref != m.Ref || ref.ID == "" || ref.Version == 0 || ref.Snapshot == "" {
		return ErrVersion
	}
	return nil
}

func (m *Meta) Record(action string, now time.Time) {
	m.Events = append(m.Events, Audit{Action: action, At: now.UTC(), Ref: m.Ref})
}
