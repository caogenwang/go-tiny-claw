package modelcall

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/caogenwang/go-tiny-claw/internal/platform/run"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

const QwenRawModel = "qwen2.5-coder-7b-instruct-mlx"

// NewQwenRawBackend selects a separate trusted profile. The operator must
// verify raw (no template, BOS, schema or other injected tokens) byte BPE,
// context >= 4096 and max_tokens enforcement for this exact instance.
func NewQwenRawBackend(c OpenAIConfig) (*OpenAIBackend, error) {
	if !c.QwenRawVerified || c.BoundsVerified || c.Model != QwenRawModel ||
		c.BaseURL != "http://127.0.0.1:1234/v1" || c.APIKey != "" ||
		c.MaxOutputTokens < 1 || c.MaxOutputTokens > 512 || c.InputTokenCeiling > 4096-c.MaxOutputTokens {
		return nil, errors.Join(ErrConfig, run.ErrCallBound)
	}
	b, err := newOpenAITransport(c, "/completions")
	if err != nil {
		return nil, err
	}
	b.qwenRaw = true
	return b, nil
}

// Every accepted scalar is NFC-stable, with no combining marks or Jamo.
// ByteLevel has no prefix space; splits preserve bytes and merges can only
// reduce the count. Reject unsupported input rather than rewriting evidence.
func qwenContent(s string) bool {
	if strings.Contains(s, "<|") || strings.Contains(s, "<tool_") || strings.Contains(s, "</tool_") {
		return false
	}
	for _, r := range s {
		switch {
		case r >= ' ' && r <= '~', r == '\n', r == '\r', r == '\t':
		case r >= 0x4e00 && r <= 0x9fff, r >= 0xff01 && r <= 0xff5e:
		case r >= 0x3000 && r <= 0x301f, strings.ContainsRune("“”‘’—…·￥¥", r):
		default:
			return false
		}
	}
	return true
}

// Render only the structured, empty-argument tool protocol. No server-side
// chat template or tool definitions participate in the prompt.
func qwenPrompt(msgs []schema.Message, limit int) (string, error) {
	if len(msgs) < 2 || len(msgs) > limit || msgs[0].Role != schema.RoleSystem {
		return "", run.ErrCallBound
	}
	var p strings.Builder
	var pending []schema.ToolCall
	for i, m := range msgs {
		if len(m.Content) > limit-p.Len() || !qwenContent(m.Content) || len(m.ToolCalls) > 4 {
			return "", run.ErrCallBound
		}
		if len(pending) > 0 {
			if m.Role != schema.RoleUser || m.ToolCallID != pending[0].ID || len(m.ToolCalls) != 0 {
				return "", run.ErrCallBound
			}
			p.WriteString("\n<tool_response>\n" + m.Content + "\n</tool_response>")
			pending = pending[1:]
			if len(pending) == 0 {
				p.WriteString("<|im_end|>\n")
			}
			continue
		}
		if m.ToolCallID != "" || (i > 0 && m.Role != schema.RoleUser && m.Role != schema.RoleAssistant) || (len(m.ToolCalls) > 0 && (m.Role != schema.RoleAssistant || m.Content != "")) {
			return "", run.ErrCallBound
		}
		p.WriteString("<|im_start|>" + string(m.Role) + "\n" + m.Content)
		if len(m.ToolCalls) == 0 {
			p.WriteString("<|im_end|>\n")
			continue
		}
		pending = m.ToolCalls
		seen := make(map[string]bool)
		for j, call := range pending {
			if !validWireName(call.ID) || seen[call.ID] || !validWireName(call.Name) || string(call.Arguments) != "{}" {
				return "", run.ErrCallBound
			}
			seen[call.ID] = true
			if j > 0 {
				p.WriteByte('\n')
			}
			p.WriteString("<tool_call>\n{\"name\": \"" + call.Name + "\", \"arguments\": {}}\n</tool_call>")
		}
		p.WriteString("<|im_end|>\n<|im_start|>user")
	}
	p.WriteString("<|im_start|>assistant\n")
	if len(pending) != 0 || p.Len() > limit {
		return "", run.ErrCallBound
	}
	return p.String(), nil
}

type qwenCompletion struct {
	Model       string          `json:"model"`
	Prompt      string          `json:"prompt"`
	MaxTokens   int             `json:"max_tokens"`
	Temperature int             `json:"temperature"`
	Format      *responseFormat `json:"response_format"`
}

func (b *OpenAIBackend) qwenRequest(msgs []schema.Message, tools []schema.ToolDefinition, output int, stream bool) ([]byte, int, error) {
	if b.format == nil || stream || len(tools) != 0 {
		return nil, 0, run.ErrCallBound
	}
	prompt, err := qwenPrompt(msgs, b.inputCeiling)
	if err != nil {
		return nil, 0, err
	}
	w := &boundedJSONBuffer{limit: b.requestBytes}
	if json.NewEncoder(w).Encode(qwenCompletion{Model: b.model, Prompt: prompt, MaxTokens: output, Format: b.format}) != nil {
		return nil, 0, ErrModelRequestSize
	}
	return w.Bytes(), len(prompt), nil
}

func decodeQwenReply(data []byte, bound, output int) (*schema.Message, bool, error) {
	var response struct {
		Model   string `json:"model"`
		Choices []struct {
			Index        *int            `json:"index"`
			FinishReason string          `json:"finish_reason"`
			Text         *string         `json:"text"`
			ToolCalls    json.RawMessage `json:"tool_calls"`
			Message      json.RawMessage `json:"message"`
			Refusal      json.RawMessage `json:"refusal"`
		} `json:"choices"`
		Usage json.RawMessage `json:"usage"`
		Error json.RawMessage `json:"error"`
	}
	if !uniqueJSONDocument(data, true) || json.Unmarshal(data, &response) != nil || response.Model != QwenRawModel || len(response.Choices) != 1 || len(response.Error) != 0 {
		return nil, false, ErrModelProtocol
	}
	choice := response.Choices[0]
	if choice.Index == nil || *choice.Index != 0 || len(choice.ToolCalls)+len(choice.Message)+len(choice.Refusal) != 0 {
		return nil, false, ErrModelProtocol
	}
	if choice.FinishReason == "length" {
		return nil, false, ErrOutputLimit
	}
	if choice.FinishReason != "stop" || choice.Text == nil || !uniqueJSONObject([]byte(*choice.Text)) {
		return nil, false, ErrModelProtocol
	}
	c := replyChoice{Index: choice.Index, FinishReason: choice.FinishReason}
	c.Message.Role, c.Message.Content = "assistant", choice.Text
	msg, complete, err := validateReply(c, response.Usage)
	if err != nil {
		return nil, false, err
	}
	if !complete || msg.Usage.PromptTokens < 1 || msg.Usage.PromptTokens > bound || msg.Usage.CompletionTokens < 1 || msg.Usage.CompletionTokens > output {
		// Expose only the counters to Settle so an out-of-bounds report
		// latches the shared budget. Never deliver the candidate.
		return &schema.Message{Usage: msg.Usage}, false, errors.Join(ErrModelProtocol, run.ErrCallUsage)
	}
	return msg, true, nil
}
