package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/caogenwang/go-tiny-claw/internal/engine"
	"github.com/caogenwang/go-tiny-claw/internal/session"
)

const (
	maxRequestBytes  = 65536
	maxPromptRunes   = 16384
	maxLegacyStreams = 128
	sseWriteTimeout  = 5 * time.Second
	sseHeartbeat     = 15 * time.Second
	shutdownTimeout  = 10 * time.Second
)

type apiError struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"request_id"`
}

type errorEnvelope struct {
	Error apiError `json:"error"`
}

func newRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// No client input or internal paths in the fallback identifier.
		return fmt.Sprintf("req_%x", time.Now().UnixNano())
	}
	return "req_" + hex.EncodeToString(b[:])
}

func writeAPIError(w http.ResponseWriter, status int, code, message string, cause error) {
	id := newRequestID()
	if cause != nil {
		log.Printf("[Web] request_id=%s code=%s: %v", id, code, cause)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Request-ID", id)
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(errorEnvelope{Error: apiError{Code: code, Message: message, RequestID: id}}); err != nil {
		log.Printf("[Web] request_id=%s response write failed", id)
	}
}

func logRunError(err error) {
	log.Printf("[Web] run failed: %v", err)
}

// Legacy done.error remains a string for the existing page, but is never a raw
// provider/filesystem error. Run-state DTOs are implemented in a later step.
func errString(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.Canceled):
		return "运行已取消"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, engine.ErrBudgetExceeded):
		return "运行预算已耗尽"
	case errors.Is(err, engine.ErrMaxTurnsExceeded):
		return "已达到运行轮数上限"
	default:
		return "运行失败，请查看服务端日志"
	}
}

func requireMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method != method {
		w.Header().Set("Allow", method)
		writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "请求方法不支持", nil)
		return false
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "查询参数无效", nil)
		return false
	}
	for _, values := range query {
		if len(values) != 1 {
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "不允许重复查询参数", nil)
			return false
		}
	}
	return true
}

// decodeBody caps bytes before decoding and rejects duplicate (even escaped)
// keys, nested duplicate keys, invalid UTF-8, unknown fields and trailing JSON.
func decodeBody(w http.ResponseWriter, r *http.Request, target any, allowEmpty bool, allowedFields ...string) bool {
	if r.Body == nil {
		if allowEmpty {
			return true
		}
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "请求体不能为空", nil)
		return false
	}
	defer r.Body.Close()
	if r.ContentLength > maxRequestBytes {
		writeAPIError(w, http.StatusRequestEntityTooLarge, "request_too_large", "请求体超过限制", nil)
		return false
	}
	if encoding := r.Header.Get("Content-Encoding"); len(r.Header.Values("Content-Encoding")) > 1 || (encoding != "" && !strings.EqualFold(encoding, "identity")) {
		writeAPIError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "不支持压缩请求体", nil)
		return false
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeAPIError(w, http.StatusRequestEntityTooLarge, "request_too_large", "请求体超过限制", nil)
		} else {
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "无法读取请求体", nil)
		}
		return false
	}
	if len(raw) == 0 && allowEmpty {
		return true
	}
	media, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if len(r.Header.Values("Content-Type")) != 1 || err != nil || media != "application/json" || (params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8")) {
		writeAPIError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "请求体必须为 UTF-8 application/json", nil)
		return false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' || !utf8.Valid(raw) || !uniqueJSON(raw) {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "JSON 格式无效或字段重复", nil)
		return false
	}
	// encoding/json matches struct fields case-insensitively; the contract does
	// not. Validate exact top-level names before the typed decoder.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "请求字段无效", nil)
		return false
	}
	for name := range fields {
		allowed := false
		for _, field := range allowedFields {
			if name == field {
				allowed = true
				break
			}
		}
		if !allowed {
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "请求字段无效", nil)
			return false
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(target); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "请求字段无效", nil)
		return false
	}
	return true
}

func uniqueJSON(raw []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var walk func(int) error
	walk = func(depth int) error {
		if depth > 64 {
			return errors.New("JSON nesting limit")
		}
		token, err := dec.Token()
		if err != nil {
			return err
		}
		delim, isDelim := token.(json.Delim)
		if !isDelim {
			return nil
		}
		switch delim {
		case '{':
			seen := make(map[string]bool)
			for dec.More() {
				key, err := dec.Token()
				if err != nil {
					return err
				}
				name, ok := key.(string)
				if !ok || seen[name] {
					return errors.New("duplicate or invalid JSON key")
				}
				seen[name] = true
				if err := walk(depth + 1); err != nil {
					return err
				}
			}
		case '[':
			for dec.More() {
				if err := walk(depth + 1); err != nil {
					return err
				}
			}
		default:
			return errors.New("unexpected JSON delimiter")
		}
		_, err = dec.Token() // decoder enforces the matching closing delimiter
		return err
	}
	if err := walk(0); err != nil {
		return false
	}
	_, err := dec.Token()
	return errors.Is(err, io.EOF)
}

func (c *chat) handleMessage(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var body struct {
		Text string `json:"text"`
	}
	if !decodeBody(w, r, &body, false, "text") {
		return
	}
	if strings.TrimSpace(body.Text) == "" || utf8.RuneCountInString(body.Text) > maxPromptRunes {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "text 必须包含正文且不超过 16384 个 Unicode 字符", nil)
		return
	}
	if err := c.start(body.Text); err != nil {
		switch {
		case errors.Is(err, errPendingFull):
			w.Header().Set("Retry-After", "1")
			writeAPIError(w, http.StatusTooManyRequests, "quota_exceeded", "运行期间接收消息数已达上限", nil)
		case errors.Is(err, errCancelPending):
			writeAPIError(w, http.StatusConflict, "cancel_pending", "取消尚未完成，请稍后提交", nil)
		default:
			w.Header().Set("Retry-After", "1")
			writeAPIError(w, http.StatusServiceUnavailable, "service_unavailable", "服务正在退出", nil)
		}
		return
	}
	w.WriteHeader(http.StatusOK) // legacy API is not durable 202 acceptance
}

func (c *chat) handleCancel(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var body struct{}
	if !decodeBody(w, r, &body, true) {
		return
	}
	c.cancelRun()
	w.WriteHeader(http.StatusOK)
}

func (c *chat) handleSession(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	events, err := session.Read(c.sessionPath())
	if errors.Is(err, os.ErrNotExist) {
		events = []session.Event{}
	} else if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "无法读取会话历史", err)
		return
	}
	if events == nil {
		events = []session.Event{}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	// Raw legacy history remains local-only until the step-6 projection replaces it.
	if err := json.NewEncoder(w).Encode(events); err != nil {
		log.Printf("[Web] history response write failed")
	}
}

func writeSSE(rc *http.ResponseController, w http.ResponseWriter, frame string) error {
	if err := rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout)); err != nil {
		return err
	}
	if n, err := io.WriteString(w, frame); err != nil {
		return err
	} else if n != len(frame) {
		return io.ErrShortWrite
	}
	if err := rc.Flush(); err != nil {
		return err
	}
	return rc.SetWriteDeadline(time.Time{}) // idle streams have no stale write deadline
}

func (c *chat) handleStream(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout)); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "当前服务不支持有界流式写入", nil)
		return
	}
	ch := c.rep.sub()
	if ch == nil {
		w.Header().Set("Retry-After", "1")
		writeAPIError(w, http.StatusServiceUnavailable, "service_unavailable", "流式连接暂不可用", nil)
		return
	}
	defer c.rep.unsub(ch)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	if err := writeSSE(rc, w, ": connected\n\n"); err != nil {
		return
	}
	ticker := time.NewTicker(sseHeartbeat)
	defer ticker.Stop()
	for {
		select {
		case msg, ok := <-ch:
			if !ok {
				return
			}
			if err := writeSSE(rc, w, "data: "+msg+"\n\n"); err != nil {
				return
			}
		case <-ticker.C:
			if err := writeSSE(rc, w, ": heartbeat\n\n"); err != nil {
				return
			}
		case <-r.Context().Done():
			return
		}
	}
}

func newWebMux(c *chat) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			writeAPIError(w, http.StatusNotFound, "not_found", "资源不存在", nil)
			return
		}
		if !requireMethod(w, r, http.MethodGet) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if _, err := io.WriteString(w, chatPage); err != nil {
			log.Printf("[Web] page response write failed")
		}
	})
	mux.HandleFunc("/api/message", c.handleMessage)
	mux.HandleFunc("/api/cancel", c.handleCancel)
	mux.HandleFunc("/api/stream", c.handleStream)
	mux.HandleFunc("/api/session", c.handleSession)
	return mux
}

func newWebServer(addr string, c *chat) *http.Server {
	return newHTTPServer(addr, newWebMux(c))
}

func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr: addr, Handler: handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16384,
		// No global WriteTimeout: every SSE frame has its own bounded deadline.
	}
}

type webShutdown interface{ shutdown(context.Context) error }

func runWebServer(ctx context.Context, srv *http.Server, listener net.Listener, c webShutdown) error {
	served := make(chan error, 1)
	go func() { served <- srv.Serve(listener) }()
	var stopped <-chan struct{}
	if lifecycle, ok := c.(interface{ shutdownDone() <-chan struct{} }); ok {
		stopped = lifecycle.shutdownDone()
	}
	var serveErr error
	consumed := false
	select {
	case serveErr = <-served:
		consumed = true
	case <-ctx.Done():
	case <-stopped:
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	chatErr := c.shutdown(shutdownCtx)
	httpErr := srv.Shutdown(shutdownCtx)
	if httpErr != nil {
		// Socket closure is not handler/worker/resource join evidence.
		httpErr = errors.Join(httpErr, srv.Close())
	}
	if !consumed {
		serveErr = <-served // Actually join Serve, including normal cancellation.
	}
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}
	err := errors.Join(serveErr, chatErr, httpErr)
	if lifecycle, ok := c.(interface{ join(error) error }); ok {
		return lifecycle.join(err) // Unbounded actual join, then pool -> permit.
	}
	return err
}
