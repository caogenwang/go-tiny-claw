package modelcall

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

// Wire-only DTOs serialize the existing derived history; they do not construct
// schema message slices or become a second source of model history. Fields match
// the pinned openai-go/v3 v3.30.0 Chat Completions contract, without SDK retries.
type openAIRequest struct {
	Model               string          `json:"model"`
	Messages            []openAIMessage `json:"messages"`
	Tools               []openAITool    `json:"tools,omitempty"`
	ResponseFormat      *responseFormat `json:"response_format,omitempty"`
	MaxCompletionTokens int             `json:"max_completion_tokens"`
	N                   int             `json:"n"`
	Stream              bool            `json:"stream"`
	StreamOptions       *streamOptions  `json:"stream_options,omitempty"`
	Store               bool            `json:"store"`
}
type responseFormat struct {
	Type       string         `json:"type"`
	JSONSchema responseSchema `json:"json_schema"`
}
type responseSchema struct {
	Name   string          `json:"name"`
	Strict bool            `json:"strict"`
	Schema json.RawMessage `json:"schema"`
}
type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}
type openAIMessage struct {
	Role       string       `json:"role"`
	Content    string       `json:"content"`
	ToolCallID string       `json:"tool_call_id,omitempty"`
	ToolCalls  []openAICall `json:"tool_calls,omitempty"`
}
type openAIFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}
type openAICall struct {
	ID       string         `json:"id"`
	Type     string         `json:"type"`
	Function openAIFunction `json:"function"`
}
type openAITool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

// boundedJSONBuffer caps the final encoded body, including JSON escaping. Tool
// definitions are trusted platform objects; their MarshalJSON methods must be
// local and finite, just like Backend.InputUpperBound itself.
type boundedJSONBuffer struct {
	bytes.Buffer
	limit int
}

func (w *boundedJSONBuffer) Write(p []byte) (int, error) {
	if len(p) > w.limit-w.Len() {
		return 0, ErrModelRequestSize
	}
	return w.Buffer.Write(p)
}

func (b *OpenAIBackend) requestBody(msgs []schema.Message, tools []schema.ToolDefinition, output int, stream bool) ([]byte, error) {
	if len(msgs) == 0 || len(msgs) > 4096 || len(tools) > 128 {
		return nil, run.ErrCallBound
	}
	if b.format != nil && (stream || len(tools) != 0) {
		return nil, run.ErrCallBound
	}
	request := openAIRequest{Model: b.model, MaxCompletionTokens: output, N: 1, Stream: stream, ResponseFormat: b.format}
	if stream {
		request.StreamOptions = &streamOptions{IncludeUsage: true}
	}
	remaining := b.requestBytes // Bound aggregate source bytes before JSON allocation.
	for _, msg := range msgs {
		if !utf8.ValidString(msg.Content) || len(msg.Content) > remaining || len(msg.ToolCalls) > 128 {
			return nil, ErrModelRequestSize
		}
		remaining -= len(msg.Content)
		wire := openAIMessage{Role: string(msg.Role), Content: msg.Content}
		switch msg.Role {
		case schema.RoleSystem:
			if msg.ToolCallID != "" || len(msg.ToolCalls) != 0 {
				return nil, run.ErrCallBound
			}
		case schema.RoleUser:
			if len(msg.ToolCalls) != 0 {
				return nil, run.ErrCallBound
			}
			if msg.ToolCallID != "" {
				if !validWireName(msg.ToolCallID) {
					return nil, run.ErrCallBound
				}
				wire.Role, wire.ToolCallID = "tool", msg.ToolCallID
			}
		case schema.RoleAssistant:
			if msg.ToolCallID != "" {
				return nil, run.ErrCallBound
			}
			for _, tc := range msg.ToolCalls {
				if len(tc.Arguments) > remaining {
					return nil, ErrModelRequestSize
				}
				remaining -= len(tc.Arguments)
				if !validWireName(tc.ID) || !validWireName(tc.Name) || !uniqueJSONObject(tc.Arguments) {
					return nil, run.ErrCallBound
				}
				wire.ToolCalls = append(wire.ToolCalls, openAICall{ID: tc.ID, Type: "function", Function: openAIFunction{Name: tc.Name, Arguments: string(tc.Arguments)}})
			}
		default:
			return nil, run.ErrCallBound // Never silently drop a derived message.
		}
		request.Messages = append(request.Messages, wire)
	}
	seen := make(map[string]bool)
	for _, tool := range tools {
		if !validWireName(tool.Name) || seen[tool.Name] || !utf8.ValidString(tool.Description) {
			return nil, run.ErrCallBound
		}
		if len(tool.Description) > remaining {
			return nil, ErrModelRequestSize
		}
		remaining -= len(tool.Description)
		seen[tool.Name] = true
		params, err := json.Marshal(tool.InputSchema)
		if err != nil {
			return nil, run.ErrCallBound
		}
		if len(params) > remaining {
			return nil, ErrModelRequestSize
		}
		remaining -= len(params)
		if !uniqueJSONObject(params) {
			return nil, run.ErrCallBound
		}
		wire := openAITool{Type: "function"}
		wire.Function.Name, wire.Function.Description, wire.Function.Parameters = tool.Name, tool.Description, params
		request.Tools = append(request.Tools, wire)
	}
	w := &boundedJSONBuffer{limit: b.requestBytes}
	if err := json.NewEncoder(w).Encode(request); err != nil {
		return nil, ErrModelRequestSize
	}
	return w.Bytes(), nil
}

func validWireName(s string) bool {
	if len(s) < 1 || len(s) > 256 {
		return false
	}
	for _, c := range s {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// Reject duplicate keys at EVERY nesting level (including escaped equivalents),
// trailing values, invalid UTF-8, and excessive nesting before typed decoding.
func uniqueJSONObject(data []byte) bool { return uniqueJSONDocument(data, false) }

// encoding/json matches struct fields case-insensitively. Reject aliases of
// interpreted response keys, otherwise e.g. usage + Usage can overwrite evidence
// despite not being duplicate JSON keys. JSON Schema property names in requests
// remain case-sensitive and are not subject to this response-only rule.
var responseWireKeys = map[string]bool{
	"text": true, "model": true,
	"delta": true, "error": true, "choices": true, "index": true, "finish_reason": true, "message": true,
	"role": true, "content": true, "tool_calls": true, "id": true, "type": true,
	"function": true, "name": true, "arguments": true, "usage": true,
	"prompt_tokens": true, "completion_tokens": true,
	"refusal": true, "prompt_tokens_details": true, "cached_tokens": true,
}

func uniqueJSONDocument(data []byte, response bool) bool {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' || !utf8.Valid(data) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if !uniqueJSONValue(d, 0, response) {
		return false
	}
	_, err := d.Token()
	return errors.Is(err, io.EOF)
}
func uniqueJSONValue(d *json.Decoder, depth int, response bool) bool {
	if depth > 64 {
		return false
	}
	token, err := d.Token()
	if err != nil {
		return false
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return true
	}
	switch delim {
	case '{':
		seen := make(map[string]bool)
		for d.More() {
			key, err := d.Token()
			name, ok := key.(string)
			if err != nil || !ok || seen[name] {
				return false
			}
			if lower := strings.ToLower(name); response && responseWireKeys[lower] && lower != name {
				return false
			}
			seen[name] = true
			if !uniqueJSONValue(d, depth+1, response) {
				return false
			}
		}
		end, err := d.Token()
		return err == nil && end == json.Delim('}')
	case '[':
		for d.More() {
			if !uniqueJSONValue(d, depth+1, response) {
				return false
			}
		}
		end, err := d.Token()
		return err == nil && end == json.Delim(']')
	default:
		return false
	}
}

func decodeOpenAIReply(data []byte) (*schema.Message, bool, error) {
	if !uniqueJSONDocument(data, true) {
		return nil, false, ErrModelProtocol
	}
	var response struct {
		Choices []replyChoice   `json:"choices"`
		Usage   json.RawMessage `json:"usage"`
	}
	if json.Unmarshal(data, &response) != nil || len(response.Choices) != 1 {
		return nil, false, ErrModelProtocol
	}
	return validateReply(response.Choices[0], response.Usage)
}

type replyChoice struct {
	Index        *int   `json:"index"`
	FinishReason string `json:"finish_reason"`
	Message      struct {
		Role      string       `json:"role"`
		Refusal   string       `json:"refusal"`
		Content   *string      `json:"content"`
		ToolCalls []openAICall `json:"tool_calls"`
	} `json:"message"`
}

func validateReply(choice replyChoice, rawUsage json.RawMessage) (*schema.Message, bool, error) {
	if choice.Index == nil || *choice.Index != 0 || choice.Message.Role != "assistant" || len(choice.Message.ToolCalls) > 128 {
		return nil, false, ErrModelProtocol
	}
	// Truncated tool arguments are common at the output limit. Preserve the hard
	// stop BEFORE parsing their incomplete JSON; no partial message is delivered.
	if choice.FinishReason == "length" {
		return nil, false, ErrOutputLimit
	}
	if choice.FinishReason == "content_filter" || choice.Message.Refusal != "" {
		return nil, false, errors.Join(ErrModelProtocol, schema.ErrRefusal)
	}
	msg := &schema.Message{Role: schema.RoleAssistant, Stop: choice.FinishReason}
	if choice.Message.Content != nil {
		msg.Content = *choice.Message.Content
	}
	seen := make(map[string]bool)
	for _, tc := range choice.Message.ToolCalls {
		args := json.RawMessage(tc.Function.Arguments)
		if tc.Type != "function" || !validWireName(tc.ID) || seen[tc.ID] || !validWireName(tc.Function.Name) || !uniqueJSONObject(args) {
			return nil, false, ErrModelProtocol
		}
		seen[tc.ID] = true
		msg.ToolCalls = append(msg.ToolCalls, schema.ToolCall{ID: tc.ID, Name: tc.Function.Name, Arguments: args})
	}
	complete := false
	if len(rawUsage) != 0 && !bytes.Equal(rawUsage, []byte("null")) {
		var usage struct {
			Prompt     *int `json:"prompt_tokens"`
			Completion *int `json:"completion_tokens"`
			Details    struct {
				Cached *int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		}
		if json.Unmarshal(rawUsage, &usage) != nil {
			return msg, false, errors.Join(ErrModelProtocol, run.ErrCallUsage)
		}
		msg.CachedInput = usage.Details.Cached
		if usage.Prompt != nil || usage.Completion != nil {
			msg.Observed = &schema.TokenCounts{Input: usage.Prompt, Output: usage.Completion}
			msg.Usage = &schema.Usage{}
			if usage.Prompt != nil {
				msg.Usage.PromptTokens = *usage.Prompt
			}
			if usage.Completion != nil {
				msg.Usage.CompletionTokens = *usage.Completion
			}
		}
		complete = usage.Prompt != nil && usage.Completion != nil
	}
	switch choice.FinishReason {
	case "stop":
		if choice.Message.Content == nil || len(msg.ToolCalls) != 0 {
			return msg, false, ErrModelProtocol
		}
	case "tool_calls":
		if len(msg.ToolCalls) == 0 {
			return msg, false, ErrModelProtocol
		}
	default: // Unsupported finish reason.
		return msg, false, ErrModelProtocol
	}
	return msg, complete, nil
}
