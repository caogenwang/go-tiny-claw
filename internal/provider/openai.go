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

func (p *OpenAIProvider) MetricIdentity() (string, string) { return "openai-compatible", p.model }

func openAIStop(reason string, refusal string) string {
	switch {
	case refusal != "" || reason == "content_filter":
		return "refusal"
	case reason == "length":
		return "output_limit"
	case reason == "stop" || reason == "tool_calls":
		return reason
	default:
		return ""
	}
}

func setOpenAIUsage(msg *schema.Message, u openai.CompletionUsage) {
	setTokenCounts(msg, tokenCount(u.PromptTokens, u.JSON.PromptTokens.Valid()),
		tokenCount(u.CompletionTokens, u.JSON.CompletionTokens.Valid()))
	cache := u.PromptTokensDetails
	msg.CachedInput = tokenCount(cache.CachedTokens, cache.JSON.CachedTokens.Valid())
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
	return p.generate(ctx, msgs, availableTools, nil)
}

// GenerateJSON sends a tool-free request to endpoints supporting json_schema.
func (p *OpenAIProvider) GenerateJSON(ctx context.Context, msgs []schema.Message, shape json.RawMessage) (*schema.Message, error) {
	if !json.Valid(shape) {
		return nil, errkind.Errorf(errkind.InvalidArgs, "无效的 JSON Schema")
	}
	return p.generate(ctx, msgs, nil, shape)
}

func (p *OpenAIProvider) generate(ctx context.Context, msgs []schema.Message, availableTools []schema.ToolDefinition, shape json.RawMessage) (*schema.Message, error) {
	openaiMsgs, openaiTools := p.buildParams(msgs, availableTools)

	params := openai.ChatCompletionNewParams{
		Model:       p.model,
		Messages:    openaiMsgs,
		Temperature: openai.Float(p.temperature),
	}
	if len(openaiTools) > 0 {
		params.Tools = openaiTools
	}
	if shape != nil {
		params.ResponseFormat.OfJSONSchema = &shared.ResponseFormatJSONSchemaParam{
			JSONSchema: shared.ResponseFormatJSONSchemaJSONSchemaParam{Name: "answer", Schema: shape, Strict: openai.Bool(true)},
		}
	}

	resp, err := p.client.Chat.Completions.New(ctx, params)
	if err != nil {
		return nil, errkind.Errorf(Classify(err), "OpenAI/Zhipu API 请求失败: %w", err)
	}
	resultMsg := &schema.Message{Role: schema.RoleAssistant}
	setOpenAIUsage(resultMsg, resp.Usage)
	if len(resp.Choices) == 0 {
		return resultMsg, errkind.Errorf(errkind.Internal, "API 返回了空的 Choices")
	}

	choice := resp.Choices[0].Message
	resultMsg.Stop = openAIStop(resp.Choices[0].FinishReason, choice.Refusal)
	if resultMsg.Stop == "refusal" || resultMsg.Stop == "output_limit" {
		return resultMsg, nil
	}
	resultMsg.Content = choice.Content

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

	params.StreamOptions = openai.ChatCompletionStreamOptionsParam{IncludeUsage: openai.Bool(true)}
	stream := p.client.Chat.Completions.NewStreaming(ctx, params)
	defer stream.Close()

	// Accumulate tool-call fragments by index.
	type tcAcc struct {
		id   string
		name string
		args strings.Builder
	}
	tcMap := map[int]*tcAcc{}
	var contentBuf strings.Builder
	var usage openai.CompletionUsage
	resultMsg := &schema.Message{Role: schema.RoleAssistant}

	for stream.Next() {
		chunk := stream.Current()

		// 最后一块可能只有 usage，没有 choices；即使拒答或截断也要读完。
		if chunk.JSON.Usage.Valid() {
			usage = chunk.Usage
		}
		if len(chunk.Choices) == 0 || resultMsg.Stop == "refusal" || resultMsg.Stop == "output_limit" {
			continue
		}
		choice := chunk.Choices[0]
		delta := choice.Delta
		if stop := openAIStop(choice.FinishReason, delta.Refusal); stop != "" {
			resultMsg.Stop = stop
		}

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
	setOpenAIUsage(resultMsg, usage)
	if err := stream.Err(); err != nil {
		return resultMsg, errkind.Errorf(Classify(err), "OpenAI 流式 API 请求失败: %w", err)
	}
	if resultMsg.Stop == "refusal" || resultMsg.Stop == "output_limit" {
		return resultMsg, nil
	}
	// SDK 将直接 EOF 也当作流结束。没有结束信号时，工具参数和正文可能均不完整。
	if resultMsg.Stop == "" {
		return resultMsg, errkind.Errorf(errkind.Internal, "OpenAI 流未返回受支持的结束原因")
	}
	resultMsg.Content = contentBuf.String()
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
