package modelcall

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"

	"github.com/caogenwang/go-tiny-claw/internal/schema"
)

type streamChunk struct {
	Choices []struct {
		Index  *int   `json:"index"`
		Finish string `json:"finish_reason"`
		Delta  *struct {
			Role    string  `json:"role"`
			Refusal string  `json:"refusal"`
			Content *string `json:"content"`
			Calls   []struct {
				Index *int `json:"index"`
				openAICall
			} `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
	Usage json.RawMessage `json:"usage"`
	Error json.RawMessage `json:"error"`
}

type callParts struct {
	id, kind, name, args strings.Builder
}

type streamReply struct {
	choice replyChoice
	text   strings.Builder
	calls  []*callParts
	usage  json.RawMessage
}

func (s *streamReply) consume(data []byte, onChunk func(string)) error {
	var chunk streamChunk
	if !uniqueJSONDocument(data, true) || json.Unmarshal(data, &chunk) != nil || len(chunk.Error) > 0 || chunk.Choices == nil {
		return ErrModelProtocol
	}
	if len(chunk.Usage) > 0 && !bytes.Equal(chunk.Usage, []byte("null")) {
		if s.usage != nil {
			return ErrModelProtocol
		}
		s.usage = chunk.Usage
	} else {
		chunk.Usage = nil
	}
	if len(chunk.Choices) == 0 && chunk.Usage != nil && s.choice.FinishReason != "" {
		return nil
	}
	if len(chunk.Choices) != 1 || s.choice.FinishReason != "" {
		return ErrModelProtocol
	}
	c := chunk.Choices[0]
	if c.Index == nil || *c.Index != 0 || c.Delta == nil || (chunk.Usage != nil && c.Finish == "") {
		return ErrModelProtocol
	}
	s.choice.Index = c.Index
	s.choice.FinishReason = c.Finish
	d := c.Delta
	if d.Refusal != "" {
		s.choice.Message.Refusal = "present"
	}
	if d.Role != "" {
		if d.Role != "assistant" {
			return ErrModelProtocol
		}
		s.choice.Message.Role = d.Role
	}
	if s.choice.Message.Role != "assistant" {
		return ErrModelProtocol
	}
	for _, part := range d.Calls {
		if part.Index == nil || *part.Index < 0 || *part.Index > len(s.calls) || *part.Index >= 128 {
			return ErrModelProtocol
		}
		if *part.Index == len(s.calls) {
			s.calls = append(s.calls, &callParts{})
		}
		call := s.calls[*part.Index]
		call.id.WriteString(part.ID)
		call.kind.WriteString(part.Type)
		call.name.WriteString(part.Function.Name)
		call.args.WriteString(part.Function.Arguments)
	}
	if d.Content != nil {
		s.choice.Message.Content = d.Content
		if *d.Content != "" {
			s.text.WriteString(*d.Content)
			onChunk(*d.Content)
		}
	}
	return nil
}

// Bound the whole wire response, including comments and tool arguments. Only
// validated text deltas reach the preview. A truncated stream cannot commit.
func decodeOpenAIStream(body io.Reader, limit int, onChunk func(string)) (*schema.Message, bool, error) {
	reader := &io.LimitedReader{R: body, N: int64(limit) + 1}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), limit+1)
	var s streamReply
	var data []byte
	done := false
	for scanner.Scan() {
		if reader.N == 0 {
			return nil, false, ErrModelResponseSize
		}
		line := scanner.Bytes()
		if bytes.HasPrefix(line, []byte(":")) {
			continue
		}
		if len(line) > 0 {
			if done || !bytes.HasPrefix(line, []byte("data:")) {
				return nil, false, ErrModelProtocol
			}
			if len(data) > 0 {
				data = append(data, '\n')
			}
			data = append(data, bytes.TrimPrefix(line[5:], []byte(" "))...)
			continue
		}
		if len(data) == 0 {
			continue
		}
		if bytes.Equal(data, []byte("[DONE]")) {
			done = true
		} else if err := s.consume(data, onChunk); err != nil {
			return nil, false, err
		}
		data = data[:0]
	}
	if reader.N == 0 {
		return nil, false, ErrModelResponseSize
	}
	if err := scanner.Err(); err != nil {
		return nil, false, modelTransportError(err)
	}
	if !done || s.choice.FinishReason == "" {
		return nil, false, ErrModelProtocol
	}
	if s.choice.Message.Content != nil {
		text := s.text.String()
		s.choice.Message.Content = &text
	}
	for _, call := range s.calls {
		s.choice.Message.ToolCalls = append(s.choice.Message.ToolCalls, openAICall{ID: call.id.String(), Type: call.kind.String(), Function: openAIFunction{Name: call.name.String(), Arguments: call.args.String()}})
	}
	return validateReply(s.choice, s.usage)
}
