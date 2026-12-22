package main

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	workspace "github.com/caogenwang/go-tiny-claw/internal/platform/session"
	"github.com/caogenwang/go-tiny-claw/internal/platform/storage"
)

var idempotencyKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)

// platformBody holds validated POST inputs only. Key is the single header value;
// prompt bytes are preserved exactly for the idempotency fingerprint.
type platformBody struct {
	corpusID, restartID, prompt, key              string
	mode, conversation, contextVersion, selection string
}

var businessSelectionPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

func readNonemptyField(fields map[string]json.RawMessage, key string, valid func(string) bool) (string, bool) {
	raw, ok := fields[key]
	if !ok {
		return "", true
	}
	var value string
	if json.Unmarshal(raw, &value) != nil || value == "" || !valid(value) {
		return "", false
	}
	return value, true
}

// Validate even while the persistence-dependent handlers are gated. Inputs may
// not smuggle host paths/identities into the next adapter or bypass HTTP limits.
func validatePlatformBody(w http.ResponseWriter, r *http.Request, sid, rid string) (platformBody, bool) {
	var out platformBody
	if r.Method == http.MethodDelete {
		if r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "删除请求不能包含请求体", nil)
			return out, false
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
	var body map[string]json.RawMessage
	if sid != "" {
		if !decodeBody(w, r, &body, false, "prompt", "mode", "context_version", "selection_ref") {
			return out, false
		}
		var prompt *string
		if json.Unmarshal(body["prompt"], &prompt) != nil || prompt == nil || !utf8.ValidString(*prompt) || strings.TrimSpace(*prompt) == "" || utf8.RuneCountInString(*prompt) > maxPromptRunes {
			writeAPIError(w, 400, "invalid_request", "prompt 必须包含正文且不超过 16384 个 Unicode 字符", nil)
			return out, false
		}
		var modeOK, contextOK, selectionOK bool
		out.mode, modeOK = readNonemptyField(body, "mode", func(s string) bool { return s == storage.BusinessMode })
		out.contextVersion, contextOK = readNonemptyField(body, "context_version", storage.ValidContextVersion)
		out.selection, selectionOK = readNonemptyField(body, "selection_ref", businessSelectionPattern.MatchString)
		if !modeOK || !contextOK || !selectionOK || (out.mode == "" && len(body) != 1) || (out.mode != "" && len(*prompt) > storage.BusinessPromptBytes) {
			writeAPIError(w, 400, "invalid_request", "业务模式、引用或正文长度无效", nil)
			return out, false
		}
		out.prompt = *prompt
		return out, true
	}
	if !decodeBody(w, r, &body, false, "corpus_id", "restart_from_run_id", "acknowledge_uncertainty", "mode", "conversation_id") {
		return out, false
	}
	if _, hasMode := body["mode"]; hasMode {
		var modeOK, conversationOK bool
		out.mode, modeOK = readNonemptyField(body, "mode", func(s string) bool { return s == storage.BusinessMode })
		out.conversation, conversationOK = readNonemptyField(body, "conversation_id", storage.ValidConversationID)
		want := 1
		if out.conversation != "" {
			want++
		}
		if !modeOK || !conversationOK || len(body) != want {
			writeAPIError(w, 400, "invalid_request", "业务会话不能指定语料或重开，分组引用必须有效", nil)
			return out, false
		}
		return out, true
	}
	if _, hasConversation := body["conversation_id"]; hasConversation {
		writeAPIError(w, 400, "invalid_request", "分组仅适用于业务会话", nil)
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
		case "conversation_id":
			valid = paged && r.URL.Path == "/api/v1/sessions" && storage.ValidConversationID(values[0])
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
