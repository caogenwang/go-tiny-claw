package main

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
)

var idempotencyKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)

// platformBody holds validated POST inputs only. Key is the single header value;
// prompt bytes are preserved exactly for the idempotency fingerprint.
type platformBody struct {
	corpusID, restartID, prompt, key string
}

// Validate even while the persistence-dependent handlers are gated. Inputs may
// not smuggle host paths/identities into the next adapter or bypass HTTP limits.
func validatePlatformBody(w http.ResponseWriter, r *http.Request, sid, rid string) (platformBody, bool) {
	var out platformBody
	if r.Method == http.MethodDelete {
		if r.Body != nil && r.Body != http.NoBody {
			if r.ContentLength != 0 {
				writeAPIError(w, http.StatusBadRequest, "invalid_request", "删除请求不能包含请求体", nil)
				return out, false
			}
		}
		return out, true
	}
	if r.Method != http.MethodPost {
		return out, true
	}
	if rid != "" {
		var body struct{}
		return out, decodeBody(w, r, &body, true)
	}
	if len(r.Header.Values("Idempotency-Key")) != 1 || !idempotencyKeyPattern.MatchString(r.Header.Get("Idempotency-Key")) {
		writeAPIError(w, 400, "invalid_request", "幂等键无效", nil)
		return out, false
	}
	out.key = r.Header.Get("Idempotency-Key")
	if sid != "" {
		var body struct {
			Prompt *string `json:"prompt"`
		}
		if !decodeBody(w, r, &body, false, "prompt") {
			return out, false
		}
		if body.Prompt == nil || !utf8.ValidString(*body.Prompt) || strings.TrimSpace(*body.Prompt) == "" || utf8.RuneCountInString(*body.Prompt) > maxPromptRunes {
			writeAPIError(w, 400, "invalid_request", "prompt 必须包含正文且不超过 16384 个 Unicode 字符", nil)
			return out, false
		}
		out.prompt = *body.Prompt
		return out, true
	}
	var body map[string]json.RawMessage
	if !decodeBody(w, r, &body, false, "corpus_id", "restart_from_run_id", "acknowledge_uncertainty") {
		return out, false
	}
	if raw, exists := body["restart_from_run_id"]; exists {
		var id *string
		var acknowledge *bool
		if len(body) != 2 || json.Unmarshal(raw, &id) != nil || id == nil || !workspace.ValidRunID(*id) || json.Unmarshal(body["acknowledge_uncertainty"], &acknowledge) != nil || acknowledge == nil || !*acknowledge {
			writeAPIError(w, 400, "invalid_request", "重开必须确认不确定性，且不能同时指定语料", nil)
			return out, false
		}
		out.restartID = *id
		return out, true
	}
	if _, exists := body["acknowledge_uncertainty"]; exists {
		writeAPIError(w, 400, "invalid_request", "重开参数不完整", nil)
		return out, false
	}
	if raw, exists := body["corpus_id"]; exists {
		var id *string
		if json.Unmarshal(raw, &id) != nil || id == nil || !validCorpusID(*id) {
			writeAPIError(w, 400, "invalid_request", "语料 ID 无效", nil)
			return out, false
		}
		out.corpusID = *id
	}
	return out, true
}

func validCorpusID(id string) bool {
	return len(id) > 2 && id[0] == 'c' && workspace.ValidSessionID("s"+id[1:])
}

func decimalSeq(s string) bool {
	n, err := strconv.ParseInt(s, 10, 64)
	return err == nil && n >= 0 && strconv.FormatInt(n, 10) == s
}

func validatePlatformQuery(w http.ResponseWriter, r *http.Request, sid string, stream, events, paged bool) bool {
	query := r.URL.Query() // requireMethod already checked parsing and duplicates
	for name, values := range query {
		valid := false
		switch name {
		case "limit":
			max := 100
			if events {
				max = 500
			}
			n, err := strconv.Atoi(values[0])
			valid = !stream && (paged || events) && err == nil && n > 0 && n <= max
		case "cursor":
			if paged && (len(values[0]) == 0 || len(values[0]) > 512) {
				writeAPIError(w, 400, "invalid_cursor", "列表游标无效", nil)
				return false
			}
			valid = paged
		case "after_seq":
			valid = (stream || events) && decimalSeq(values[0])
		}
		if !valid {
			writeAPIError(w, 400, "invalid_request", "查询参数无效", nil)
			return false
		}
	}
	if stream && len(r.Header.Values("Last-Event-ID")) > 0 {
		parts := strings.Split(r.Header.Get("Last-Event-ID"), ":")
		if len(r.Header.Values("Last-Event-ID")) != 1 || len(parts) != 2 || parts[0] != sid || !decimalSeq(parts[1]) {
			writeAPIError(w, 400, "invalid_cursor", "流游标不属于当前会话或格式无效", nil)
			return false
		}
	}
	return true
}
