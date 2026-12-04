package provider

import (
	"context"
	"encoding/json"
	"os"
	"strings"

	"github.com/caogenwang/go-tiny-claw/internal/errkind"
	"github.com/caogenwang/go-tiny-claw/internal/schema"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/shared"
)

type OpenAIProvider struct {
	client      openai.Client
	model       string
	temperature float64
}

// SetTemperature 设置采样温度。默认 0：同一提示词与工具集必须给出可比较的结果，
// 否则跑分无法区分「改动变好了」和「这次运气好」。
func (p *OpenAIProvider) SetTemperature(t float64) {
	p.temperature = t
}

// NewOpenAICompatibleProvider 连接任意 OpenAI 兼容端点：LM Studio、vLLM、Ollama、智谱等。
// apiKey 为空时填入占位值，因为本地服务通常不校验鉴权，但客户端要求非空。
func NewOpenAICompatibleProvider(baseURL, apiKey, model string) *OpenAIProvider {
	if apiKey == "" {
		apiKey = "not-needed"
	}
	return &OpenAIProvider{
		client: openai.NewClient(option.WithAPIKey(apiKey), option.WithBaseURL(baseURL)),
		model:  model,
	}
}

// NewZhipuOpenAIProvider 连接智谱端点，凭证取自 ZHIPU_API_KEY。
func NewZhipuOpenAIProvider(model string) *OpenAIProvider {
	apiKey := os.Getenv("ZHIPU_API_KEY")
	if apiKey == "" {
		panic("请设置 ZHIPU_API_KEY 环境变量")
	}
	return NewOpenAICompatibleProvider(DefaultZhipuBaseURL, apiKey, model)
}

func (p *OpenAIProvider) Generate(ctx context.Context, msgs []schema.Message, availableTools []schema.ToolDefinition) (*schema.Message, error) {
	openaiMsgs, openaiTools := p.buildParams(msgs, availableTools)

	params := openai.ChatCompletionNewParams{
		Model:       p.model,
		Messages:    openaiMsgs,
		Temperature: openai.Float(p.temperature),
	}
	if len(openaiTools) > 0 {
		params.Tools = openaiTools
	}

	resp, err := p.client.Chat.Completions.New(ctx, params)
	if err != nil {
		return nil, errkind.Errorf(Classify(err), "OpenAI/Zhipu API 请求失败: %w", err)
	}
	if len(resp.Choices) == 0 {
		return nil, errkind.Errorf(errkind.Internal, "API 返回了空的 Choices")
	}

	choice := resp.Choices[0].Message
	resultMsg := &schema.Message{
		Role:    schema.RoleAssistant,
		Content: choice.Content,
	}

	if resp.Usage.PromptTokens > 0 || resp.Usage.CompletionTokens > 0 {
		resultMsg.Usage = &schema.Usage{
			PromptTokens:     int(resp.Usage.PromptTokens),
			CompletionTokens: int(resp.Usage.CompletionTokens),
		}
	}

	for _, tc := range choice.ToolCalls {
		if tc.Type == "function" {
			resultMsg.ToolCalls = append(resultMsg.ToolCalls, schema.ToolCall{
				ID:        tc.ID,
				Name:      tc.Function.Name,
				Arguments: []byte(tc.Function.Arguments),
			})
		}
	}

	return resultMsg, nil
}

// GenerateStream implements StreamingProvider. It sends text deltas to onChunk
// as they arrive and returns the fully assembled Message when the stream ends.
// Tool-call argument fragments are accumulated across chunks and returned in
// the final Message's ToolCalls slice, exactly as Generate does.
func (p *OpenAIProvider) GenerateStream(
	ctx context.Context,
	msgs []schema.Message,
	availableTools []schema.ToolDefinition,
	onChunk func(text string),
) (*schema.Message, error) {
	openaiMsgs, openaiTools := p.buildParams(msgs, availableTools)

	params := openai.ChatCompletionNewParams{
		Model:       p.model,
		Messages:    openaiMsgs,
		Temperature: openai.Float(p.temperature),
	}
	if len(openaiTools) > 0 {
		params.Tools = openaiTools
	}

	stream := p.client.Chat.Completions.NewStreaming(ctx, params)

	// Accumulate tool-call fragments by index.
	type tcAcc struct {
		id   string
		name string
		args strings.Builder
	}
	tcMap := map[int]*tcAcc{}
	var contentBuf strings.Builder
	var promptTokens, completionTokens int64

	for stream.Next() {
		chunk := stream.Current()

		// Usage may arrive in the last chunk (stream_options.include_usage).
		if chunk.Usage.PromptTokens > 0 {
			promptTokens = chunk.Usage.PromptTokens
			completionTokens = chunk.Usage.CompletionTokens
		}

		if len(chunk.Choices) == 0 {
			continue
		}
		delta := chunk.Choices[0].Delta

		// Text delta.
		if delta.Content != "" {
			contentBuf.WriteString(delta.Content)
			if onChunk != nil {
				onChunk(delta.Content)
			}
		}

		// Tool-call deltas.
		for _, tc := range delta.ToolCalls {
			idx := int(tc.Index)
			if _, ok := tcMap[idx]; !ok {
				tcMap[idx] = &tcAcc{}
			}
			acc := tcMap[idx]
			if tc.ID != "" {
				acc.id = tc.ID
			}
			if tc.Function.Name != "" {
				acc.name = tc.Function.Name
			}
			acc.args.WriteString(tc.Function.Arguments)
		}
	}
	if err := stream.Err(); err != nil {
		return nil, errkind.Errorf(Classify(err), "OpenAI 流式 API 请求失败: %w", err)
	}

	resultMsg := &schema.Message{
		Role:    schema.RoleAssistant,
		Content: contentBuf.String(),
	}
	if promptTokens > 0 || completionTokens > 0 {
		resultMsg.Usage = &schema.Usage{
			PromptTokens:     int(promptTokens),
			CompletionTokens: int(completionTokens),
		}
	}
	// Reconstruct tool calls in index order.
	for i := 0; ; i++ {
		acc, ok := tcMap[i]
		if !ok {
			break
		}
		resultMsg.ToolCalls = append(resultMsg.ToolCalls, schema.ToolCall{
			ID:        acc.id,
			Name:      acc.name,
			Arguments: []byte(acc.args.String()),
		})
	}
	return resultMsg, nil
}

// buildParams converts schema messages and tool definitions to openai-go types.
// Extracted so both Generate and GenerateStream share the same conversion logic.
func (p *OpenAIProvider) buildParams(
	msgs []schema.Message,
	availableTools []schema.ToolDefinition,
) ([]openai.ChatCompletionMessageParamUnion, []openai.ChatCompletionToolUnionParam) {
	var openaiMsgs []openai.ChatCompletionMessageParamUnion
	for _, msg := range msgs {
		switch msg.Role {
		case schema.RoleSystem:
			openaiMsgs = append(openaiMsgs, openai.SystemMessage(msg.Content))
		case schema.RoleUser:
			if msg.ToolCallID != "" {
				openaiMsgs = append(openaiMsgs, openai.ToolMessage(msg.Content, msg.ToolCallID))
			} else {
				openaiMsgs = append(openaiMsgs, openai.UserMessage(msg.Content))
			}
		case schema.RoleAssistant:
			astParam := openai.ChatCompletionAssistantMessageParam{}
			astParam.Content = openai.ChatCompletionAssistantMessageParamContentUnion{
				OfString: openai.String(msg.Content),
			}
			if len(msg.ToolCalls) > 0 {
				var toolCalls []openai.ChatCompletionMessageToolCallUnionParam
				for _, tc := range msg.ToolCalls {
					toolCalls = append(toolCalls, openai.ChatCompletionMessageToolCallUnionParam{
						OfFunction: &openai.ChatCompletionMessageFunctionToolCallParam{
							ID:   tc.ID,
							Type: "function",
							Function: openai.ChatCompletionMessageFunctionToolCallFunctionParam{
								Name:      tc.Name,
								Arguments: string(tc.Arguments),
							},
						},
					})
				}
				astParam.ToolCalls = toolCalls
			}
			openaiMsgs = append(openaiMsgs, openai.ChatCompletionMessageParamUnion{
				OfAssistant: &astParam,
			})
		}
	}

	var openaiTools []openai.ChatCompletionToolUnionParam
	for _, toolDef := range availableTools {
		var params shared.FunctionParameters
		if m, ok := toolDef.InputSchema.(map[string]interface{}); ok {
			params = shared.FunctionParameters(m)
		} else {
			b, _ := json.Marshal(toolDef.InputSchema)
			_ = json.Unmarshal(b, &params)
		}
		openaiTools = append(openaiTools, openai.ChatCompletionFunctionTool(
			shared.FunctionDefinitionParam{
				Name:        toolDef.Name,
				Description: openai.String(toolDef.Description),
				Parameters:  params,
			},
		))
	}
	return openaiMsgs, openaiTools
}
