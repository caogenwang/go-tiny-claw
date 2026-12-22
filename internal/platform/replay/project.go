package replay

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

// A struct decoder accepts case-insensitive aliases and duplicate fields. At
// the disclosure boundary use exact keys and reject ambiguity instead. Raw
// values in this map are NEVER part of a PublicEvent.
func object(raw []byte) (map[string]json.RawMessage, bool) {
	d := json.NewDecoder(bytes.NewReader(raw))
	t, err := d.Token()
	if err != nil || t != json.Delim('{') || !utf8.Valid(raw) {
		return nil, false
	}
	out := make(map[string]json.RawMessage)
	for d.More() {
		t, err := d.Token()
		k, ok := t.(string)
		if err != nil || !ok {
			return nil, false
		}
		if _, exists := out[k]; exists {
			return nil, false
		}
		var v json.RawMessage
		if err := d.Decode(&v); err != nil {
			return nil, false
		}
		out[k] = v
	}
	if t, err := d.Token(); err != nil || t != json.Delim('}') {
		return nil, false
	}
	_, err = d.Token()
	return out, err == io.EOF
}

func field[T any](m map[string]json.RawMessage, k string) (v T, ok bool) {
	raw := m[k]
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return v, false
	}
	err := json.Unmarshal(raw, &v)
	return v, err == nil
}

func toolName(s string) string {
	switch s {
	case "read_file", "grep", "glob":
		return s
	}
	return "unknown"
}

var plainID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

// The provider adapter accepts IDs longer than the public 128-char maximum.
// Keep call/result correlation without truncation, paths or control characters.
func callID(s string) string {
	const reserved = "web_hash_"
	if plainID.MatchString(s) && !strings.HasPrefix(s, reserved) {
		return s
	}
	sum := sha256.Sum256([]byte(s))
	return reserved + hex.EncodeToString(sum[:])
}

type toolCall struct {
	CallID string `json:"call_id"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

func validReason(s string) bool {
	switch s {
	case session.ReasonContinue, session.ReasonModelStopped, session.ReasonMaxTurns, session.ReasonBudget, session.ReasonError:
		return true
	}
	return false
}

func project(sid string, row Row) (data any, wait bool, err error) {
	ev := row.Event
	if row.BusinessStage != 0 && ev.Type != session.TypeSessionEnd &&
		!(row.BusinessStage == run.BusinessRoute && ev.Type == session.TypeUserMessage) {
		return nil, false, nil // Includes the derived user/prompt event and all model/tool content.
	}
	switch ev.Type {
	case session.TypeUserMessage, session.TypeAssistantMessage, session.TypeToolResult, session.TypeAssistantError, session.TypeTurnStart, session.TypeTurnEnd, session.TypeSessionEnd:
	default:
		return nil, false, nil // private and future types are never forwarded
	}
	m, ok := object(ev.Data)
	if !ok {
		return nil, false, session.ErrCorrupt
	}
	switch ev.Type {
	case session.TypeUserMessage:
		if s, ok := field[string](m, "content"); ok {
			return map[string]any{"content": s}, false, nil
		}
	case session.TypeAssistantMessage:
		phase, ok := field[string](m, "phase")
		if !ok {
			break
		}
		content, ok := field[string](m, "content")
		if !ok {
			break
		}
		if phase == session.PhaseThinking {
			return map[string]any{"phase": phase, "content": content}, false, nil
		}
		if phase != session.PhaseAction {
			return nil, false, nil
		}
		calls := []toolCall{}
		if _, exists := m["tool_calls"]; exists {
			raw, ok := field[[]json.RawMessage](m, "tool_calls")
			if !ok {
				break
			}
			for _, item := range raw {
				c, ok := object(item)
				id, goodID := field[string](c, "id")
				name, goodName := field[string](c, "name")
				if !ok || !goodID || id == "" || !goodName {
					return nil, false, session.ErrCorrupt
				}
				calls = append(calls, toolCall{callID(id), toolName(name), "requested"})
			}
		}
		return map[string]any{"phase": phase, "content": content, "tool_calls": calls}, false, nil
	case session.TypeToolResult:
		id, idOK := field[string](m, "call_id")
		name, nameOK := field[string](m, "name")
		failed, ok := field[bool](m, "is_error")
		if !idOK || id == "" || !nameOK || !ok {
			break
		}
		status := "succeeded"
		var kind *errkind.Kind
		if failed {
			status = "failed"
			k := safeKind(m)
			kind = &k
		}
		return map[string]any{"call_id": callID(id), "name": toolName(name), "status": status, "error_kind": kind}, false, nil
	case session.TypeAssistantError:
		return map[string]any{"error_kind": safeKind(m), "message": "模型调用失败"}, false, nil
	case session.TypeTurnStart, session.TypeTurnEnd:
		turn, ok := field[int64](m, "turn")
		if !ok || turn < 1 || turn > 1<<53-1 {
			break
		}
		v := map[string]any{"turn": turn}
		if ev.Type == session.TypeTurnEnd {
			reason, ok := field[string](m, "reason")
			if !ok || !validReason(reason) {
				break
			}
			v["reason"] = reason
		}
		return v, false, nil
	case session.TypeSessionEnd:
		s := row.Run
		reason, ok := field[string](m, "reason")
		if !ok || !validReason(reason) || reason == session.ReasonContinue || s == nil || s.Validate() != nil || s.ID != row.RunID || s.SessionID != sid || s.EventRange.EndSeq == nil || *s.EventRange.EndSeq != strconv.FormatInt(ev.Seq, 10) {
			break
		}
		if !run.Terminal(s.Status) {
			return nil, true, nil
		}
		// Only the run snapshot supplies status/reason/interval usage. Never
		// copy cumulative session/end.usage, nor synthesize a missing end.
		return map[string]any{"reason": *s.Reason, "status": s.Status, "recorded_usage": s.RecordedUsage}, false, nil
	}
	return nil, false, session.ErrCorrupt
}

func safeKind(m map[string]json.RawMessage) errkind.Kind {
	k, ok := field[errkind.Kind](m, "error_kind")
	if ok && k.Valid() {
		return k
	}
	return errkind.Internal
}
