package modelcall

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

var (
	ErrModelHTTP         = errors.New("model HTTP request failed")
	ErrModelProtocol     = errors.New("invalid model protocol response")
	ErrModelRequestSize  = errors.New("model request exceeds byte limit")
	ErrModelResponseSize = errors.New("model response exceeds byte limit")
	ErrOutputLimit       = errors.New("model output token limit reached")
)

// HTTPStatusError never contains the endpoint, headers, body or credentials.
// It is internal execution evidence, not a public API error DTO.
type HTTPStatusError struct{ Status int }

func (e *HTTPStatusError) Error() string { return fmt.Sprintf("model HTTP status %d", e.Status) }
func (e *HTTPStatusError) Unwrap() error { return ErrModelHTTP }

// OpenAIConfig is immutable trusted deployment configuration, NEVER a request
// field. BoundsVerified attests that this exact endpoint/model rejects inputs
// beyond InputTokenCeiling (including tools/protocol overhead) and enforces
// max_completion_tokens, including reasoning output. Positive numbers alone
// are not proof. Unknown/unverified compatible endpoints must not be enabled.
// Reserve uses the whole input ceiling: deliberately conservative, no tokenizer
// approximation or hidden billable token-count request. A false administrator
// attestation cannot be made true by this adapter or local response truncation.
type OpenAIConfig struct {
	BaseURL, APIKey, Model             string
	BoundsVerified                     bool
	QwenRawVerified                    bool // Only for NewQwenRawBackend, never chat.
	InputTokenCeiling, MaxOutputTokens int
	MaxRequestBytes, MaxResponseBytes  int
	Timeout                            time.Duration
	RootCAs                            *x509.CertPool
}

type OpenAIBackend struct {
	endpoint, apiKey, model                              string
	inputCeiling, maxOutput, requestBytes, responseBytes int
	timeout                                              time.Duration
	client                                               *http.Client
	format                                               *responseFormat
	qwenRaw                                              bool
}

var _ Backend = (*OpenAIBackend)(nil)

// Used only with the private finite bytes.Reader body. The done channel publishes
// closeErr and acknowledges the transport's otherwise asynchronous Close.
type confirmedRequestBody struct {
	io.ReadCloser
	once     sync.Once
	done     chan struct{}
	closeErr error
}

func (b *confirmedRequestBody) Close() error {
	b.once.Do(func() { b.closeErr = b.ReadCloser.Close(); close(b.done) })
	return b.closeErr
}

func NewOpenAIBackend(c OpenAIConfig) (*OpenAIBackend, error) {
	if !c.BoundsVerified || c.QwenRawVerified {
		return nil, errors.Join(ErrConfig, run.ErrCallBound)
	}
	return newOpenAITransport(c, "/chat/completions")
}

func newOpenAITransport(c OpenAIConfig, path string) (*OpenAIBackend, error) {
	if c.InputTokenCeiling < 1 || c.MaxOutputTokens < 1 || c.MaxOutputTokens > math.MaxInt-c.InputTokenCeiling {
		return nil, errors.Join(ErrConfig, run.ErrCallBound)
	}
	u, err := url.Parse(c.BaseURL)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || u.RawPath != "" || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, ErrConfig
	}
	ip := net.ParseIP(u.Hostname())
	loopback := u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
	if (u.Scheme == "http" && !loopback) || (!loopback && c.APIKey == "") || strings.TrimSpace(c.Model) != c.Model || c.Model == "" || len(c.Model) > 256 ||
		strings.ContainsAny(c.Model, "\r\n\x00") || strings.ContainsAny(c.APIKey, "\r\n\x00") || len(c.APIKey) > 4096 ||
		c.MaxRequestBytes < 1 || c.MaxRequestBytes > 8<<20 || c.MaxResponseBytes < 1 || c.MaxResponseBytes > 16<<20 || c.Timeout <= 0 || c.Timeout > time.Minute {
		return nil, ErrConfig
	}
	u.Path = strings.TrimRight(u.Path, "/") + path
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}}
	if c.RootCAs != nil {
		tlsConfig.RootCAs = c.RootCAs.Clone()
	}
	transport := &http.Transport{
		// Do not inherit proxy credentials/configuration from process env.
		Proxy:                  nil,
		DialContext:            (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		TLSClientConfig:        tlsConfig,
		TLSHandshakeTimeout:    5 * time.Second,
		ResponseHeaderTimeout:  c.Timeout,
		MaxResponseHeaderBytes: 64 << 10,
		MaxConnsPerHost:        32,
		DisableCompression:     true,
		// HTTP/1 fresh connections eliminate reused-connection retries. Disable
		// HTTP/2 as well, which has its own automatic REFUSED_STREAM retry path.
		DisableKeepAlives: true,
		ForceAttemptHTTP2: false,
		TLSNextProto:      make(map[string]func(string, *tls.Conn) http.RoundTripper),
	}
	return &OpenAIBackend{
		endpoint: u.String(), apiKey: c.APIKey, model: c.Model,
		inputCeiling: c.InputTokenCeiling, maxOutput: c.MaxOutputTokens,
		requestBytes: c.MaxRequestBytes, responseBytes: c.MaxResponseBytes, timeout: c.Timeout,
		client: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}, nil
}

// WithJSONSchema returns an immutable non-streaming request variant sharing
// the verified transport. Both preflight and generation include the schema.
func (b *OpenAIBackend) WithJSONSchema(shape string) (*OpenAIBackend, error) {
	if len(shape) > b.requestBytes || !uniqueJSONObject([]byte(shape)) {
		return nil, ErrConfig
	}
	variant := *b
	variant.format = &responseFormat{Type: "json_schema", JSONSchema: responseSchema{
		Name: "answer", Strict: true, Schema: json.RawMessage(shape),
	}}
	return &variant, nil
}

func (b *OpenAIBackend) prepareRequest(msgs []schema.Message, tools []schema.ToolDefinition, output int, stream bool) ([]byte, int, error) {
	if b.qwenRaw {
		return b.qwenRequest(msgs, tools, output, stream)
	}
	body, err := b.requestBody(msgs, tools, output, stream)
	return body, b.inputCeiling, err
}

func (b *OpenAIBackend) InputUpperBound(ctx context.Context, msgs []schema.Message, tools []schema.ToolDefinition) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	_, bound, err := b.prepareRequest(msgs, tools, b.maxOutput, false)
	if err != nil {
		return 0, errors.Join(run.ErrCallBound, err)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return bound, nil
}

// A transport timer may fire before the call context publishes its deadline.
// Preserve the hard stop, never the underlying URL, address or error text.
func modelTransportError(err error) error {
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		return errors.Join(ErrModelHTTP, ErrCallTimeout)
	}
	return ErrModelHTTP
}

// GenerateBounded performs one non-streaming HTTP/1 POST. No SDK client, retry
// middleware, redirects, replayable body or alternate output parameter is used.
// A caller's deadline can only be shortened; even standalone calls are finite.
func (b *OpenAIBackend) GenerateBounded(ctx context.Context, msgs []schema.Message, tools []schema.ToolDefinition, output int) (reply Reply, callErr error) {
	return b.generate(ctx, msgs, tools, output, nil)
}
func (b *OpenAIBackend) GenerateStreamBounded(ctx context.Context, msgs []schema.Message, tools []schema.ToolDefinition, output int, onChunk func(string)) (Reply, error) {
	if onChunk == nil {
		return Reply{ResourcesClosed: true}, ErrModelProtocol
	}
	return b.generate(ctx, msgs, tools, output, onChunk)
}
func (b *OpenAIBackend) generate(ctx context.Context, msgs []schema.Message, tools []schema.ToolDefinition, output int, onChunk func(string)) (reply Reply, callErr error) {
	reply.ResourcesClosed = true // No response resource exists yet.
	if output < 1 || output > b.maxOutput {
		return reply, run.ErrCallBound
	}
	callCtx, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()
	defer func() {
		if err := callCtx.Err(); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				err = errors.Join(ErrCallTimeout, err)
			}
			callErr = errors.Join(callErr, err)
			reply.UsageComplete = false
		}
	}()
	if err := callCtx.Err(); err != nil {
		return reply, err
	}
	body, bound, err := b.prepareRequest(msgs, tools, output, onChunk != nil)
	if err != nil {
		return reply, errors.Join(run.ErrCallBound, err)
	}
	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, b.endpoint, bytes.NewReader(body))
	if err != nil {
		return reply, ErrConfig
	}
	req.GetBody = nil // No replay, including transport retry or redirect replay.
	requestBody := &confirmedRequestBody{ReadCloser: req.Body, done: make(chan struct{})}
	req.Body = requestBody
	// net/http permits asynchronous request-body closure after RoundTrip returns.
	// Join that closure too; cancellation alone must not release the call lease.
	defer func() {
		<-requestBody.done
		if requestBody.closeErr != nil {
			reply.ResourcesClosed = false
			reply.UsageComplete = false
			callErr = errors.Join(callErr, ErrResourcesUnconfirmed)
		}
	}()
	req.Header.Set("Content-Type", "application/json")
	accept := "application/json"
	if onChunk != nil {
		accept = "text/event-stream"
	}
	req.Header.Set("Accept", accept)
	if b.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+b.apiKey)
	}
	resp, err := b.client.Do(req)
	if resp != nil && resp.Body != nil {
		defer func() {
			if err := resp.Body.Close(); err != nil {
				reply.ResourcesClosed = false
				reply.UsageComplete = false
				callErr = errors.Join(callErr, ErrResourcesUnconfirmed)
			}
		}()
	}
	if err != nil {
		return reply, modelTransportError(err)
	} // Do not return URL/error text.
	if resp == nil || resp.Body == nil {
		return reply, ErrModelProtocol
	}
	if resp.StatusCode != http.StatusOK {
		return reply, &HTTPStatusError{Status: resp.StatusCode}
	}
	media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	encoding := resp.Header.Get("Content-Encoding")
	if err != nil || media != accept || (encoding != "" && encoding != "identity") {
		return reply, ErrModelProtocol
	}
	if onChunk != nil {
		reply.Message, reply.UsageComplete, callErr = decodeOpenAIStream(resp.Body, b.responseBytes, onChunk)
		return reply, callErr
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(b.responseBytes)+1))
	if err != nil {
		return reply, modelTransportError(err)
	}
	if len(data) > b.responseBytes {
		return reply, ErrModelResponseSize
	}
	if b.qwenRaw {
		reply.Message, reply.UsageComplete, callErr = decodeQwenReply(data, bound, output)
		return reply, callErr
	}
	message, complete, err := decodeOpenAIReply(data)
	reply.Message, reply.UsageComplete = message, complete
	if b.format != nil && err == nil && (message.Stop != "stop" || !uniqueJSONObject([]byte(message.Content))) {
		return reply, ErrModelProtocol
	}
	return reply, err
}
