package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ForwardAsResponses 为 Gemini 原生账号提供 Responses 入口，并双向还原客户端工具协议。
func (s *GeminiMessagesCompatService) ForwardAsResponses(ctx context.Context, c *gin.Context, account *Account, body []byte) (*ForwardResult, error) {
	start := time.Now()
	if account == nil || account.Platform != PlatformGemini {
		return nil, s.writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", "Gemini account required")
	}
	normalized, _, err := normalizeOpenAIResponsesLegacyIngressWithConfig(s.cfg, body)
	if err != nil {
		return nil, s.writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
	}
	// 被动声明 image_gen namespace 不等于实际生图，普通 Codex 请求仍可通过。
	if IsExplicitImageGenerationIntent(openAIResponsesEndpoint, "", normalized) {
		return nil, s.writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", "Gemini Responses does not support image generation; use the images endpoint")
	}
	if err := validateGeminiResponsesToolChoice(normalized); err != nil {
		return nil, s.writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
	}
	adapted, mapping, err := adaptResponsesClientToolsForAnthropic(normalized)
	if err != nil {
		return nil, s.writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
	}
	var request apicompat.ResponsesRequest
	if err := json.Unmarshal(adapted, &request); err != nil {
		return nil, s.writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", "Failed to parse request body")
	}
	if strings.TrimSpace(request.Model) == "" {
		return nil, s.writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", "model is required")
	}
	// Gemini 原生接口没有 Responses 的服务端历史存储，不能丢弃续接 ID 后伪装成完整会话。
	if request.PreviousResponseID != "" {
		return nil, s.writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", "Gemini requires full input history; previous_response_id is not supported")
	}
	anthropic, err := apicompat.ResponsesToAnthropicRequest(&request)
	if err != nil {
		return nil, s.writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
	}
	anthropic.Stream = request.Stream
	claudeBody, err := json.Marshal(anthropic)
	if err != nil {
		return nil, fmt.Errorf("encode Gemini Responses request: %w", err)
	}
	var responseFormat json.RawMessage
	if request.Text != nil {
		// 复用既有格式转换，避免漏掉 JSON schema 的 name、strict 等约束。
		chat, err := apicompat.ResponsesToChatCompletionsRequest(&request)
		if err != nil {
			return nil, s.writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		}
		responseFormat = chat.ResponseFormat
	}
	return s.forwardClaudeBodyAsOpenAI(ctx, c, account, claudeBody, responseFormat, request.Model, request.Stream, false, start, &mapping)
}

// handleGeminiResponsesNonStreamingResponse 聚合原生响应并保留工具调用 ID 和实际计费使用量。
func (s *GeminiMessagesCompatService) handleGeminiResponsesNonStreamingResponse(c *gin.Context, resp *http.Response, startTime time.Time, model string, isOAuth, upstreamStream bool, mapping apicompat.ResponsesClientToolMapping) (*ClaudeUsage, error) {
	var response *apicompat.ResponsesResponse
	var usage *ClaudeUsage
	if upstreamStream {
		// Code Assist 对非流式客户端仍返回 SSE；共用工具状态机，但不写客户端中间事件。
		stream, err := s.handleOpenAIStreamingResponseFromGemini(c, resp, startTime, model, isOAuth, false, &mapping, func(event apicompat.ResponsesStreamEvent) {
			if event.Type == "response.completed" || event.Type == "response.incomplete" {
				response = event.Response
			}
		})
		if stream != nil {
			usage = stream.usage
		}
		if err != nil || response == nil {
			return usage, s.writeChatCompletionsError(c, http.StatusBadGateway, "upstream_error", "Gemini upstream stream ended before a complete response")
		}
	} else {
		raw, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, openAITooLargeError)
		if err != nil {
			return nil, err
		}
		if isOAuth {
			if unwrapped, unwrapErr := unwrapGeminiResponse(raw); unwrapErr == nil {
				raw = unwrapped
			}
		}
		var native map[string]any
		if err := json.Unmarshal(raw, &native); err != nil {
			return nil, s.writeChatCompletionsError(c, http.StatusBadGateway, "upstream_error", "Failed to parse upstream response")
		}
		response, usage, err = geminiResponseToResponses(native, model, raw, nil)
		if err != nil {
			return nil, fmt.Errorf("convert Gemini Responses response: %w", err)
		}
	}
	payload, err := json.Marshal(response)
	if err != nil {
		return nil, fmt.Errorf("encode Gemini Responses response: %w", err)
	}
	payload, _, err = apicompat.RestoreResponsesClientToolPayload(payload, mapping)
	if err != nil {
		return nil, fmt.Errorf("restore Gemini Responses client tools: %w", err)
	}
	responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	c.Data(http.StatusOK, "application/json", payload)
	return usage, nil
}

// validateGeminiResponsesToolChoice 拒绝无法保持语义的工具选择，避免适配器静默放宽约束。
func validateGeminiResponsesToolChoice(body []byte) error {
	choice := gjson.GetBytes(body, "tool_choice")
	if choice.Type == gjson.Null {
		return nil
	}
	if choice.Type == gjson.String {
		switch choice.String() {
		case "auto", "none", "required":
			return nil
		}
	} else if choice.IsObject() {
		switch choice.Get("type").String() {
		case "function", "custom":
			name := choice.Get("name")
			if !name.Exists() && choice.Get("type").String() == "function" {
				name = choice.Get("function.name")
			}
			if name.Type == gjson.String && strings.TrimSpace(name.String()) != "" {
				return nil
			}
		case "tool_search":
			return nil
		}
	}
	return fmt.Errorf("gemini Responses does not support this tool_choice; use auto, none, required, or a declared function/custom tool")
}

// applyGeminiResponsesToolChoice 将适配后的选择转换为原生约束，并检查目标函数确实存在。
func applyGeminiResponsesToolChoice(geminiBody, claudeBody []byte) ([]byte, error) {
	choice := gjson.GetBytes(claudeBody, "tool_choice")
	if choice.Type == gjson.Null {
		return geminiBody, nil
	}
	config := map[string]any{}
	name := ""
	switch choice.Get("type").String() {
	case "auto":
		config["mode"] = "AUTO"
	case "none":
		config["mode"] = "NONE"
	case "any":
		config["mode"] = "ANY"
	case "tool":
		config["mode"] = "ANY"
		name = choice.Get("name").String()
		config["allowedFunctionNames"] = []string{name}
	default:
		return nil, fmt.Errorf("gemini Responses cannot map tool_choice to a declared function")
	}
	if config["mode"] == "ANY" {
		found := false
		gjson.GetBytes(geminiBody, "tools").ForEach(func(_, tool gjson.Result) bool {
			tool.Get("functionDeclarations").ForEach(func(_, function gjson.Result) bool {
				found = name == "" || function.Get("name").String() == name
				return !found
			})
			return !found
		})
		if !found {
			return nil, fmt.Errorf("gemini Responses tool_choice requires a declared function")
		}
	}
	return sjson.SetBytes(geminiBody, "toolConfig.functionCallingConfig", config)
}

// geminiResponseToResponses 将 Gemini 正文、工具调用和计费使用量转换为 Responses。
func geminiResponseToResponses(
	geminiResp map[string]any,
	originalModel string,
	rawData []byte,
	usageOverride *ClaudeUsage,
) (*apicompat.ResponsesResponse, *ClaudeUsage, error) {
	claudeRespMap, usage := convertGeminiToClaudeMessage(geminiResp, originalModel, rawData, true)
	if usageOverride != nil && (usageOverride.InputTokens > 0 || usageOverride.OutputTokens > 0 || usageOverride.CacheReadInputTokens > 0) {
		usage = usageOverride
	}
	// 两种上游响应共用同一口径：Claude 普通输入不含缓存，Responses 总输入包含缓存。
	if usageMap, ok := claudeRespMap["usage"].(map[string]any); ok {
		usageMap["input_tokens"] = usage.InputTokens
		usageMap["output_tokens"] = usage.OutputTokens
		usageMap["cache_read_input_tokens"] = usage.CacheReadInputTokens
	}

	claudeBytes, err := json.Marshal(claudeRespMap)
	if err != nil {
		return nil, nil, err
	}
	var anthropicResp apicompat.AnthropicResponse
	if err := json.Unmarshal(claudeBytes, &anthropicResp); err != nil {
		return nil, nil, err
	}
	responsesResp := apicompat.AnthropicToResponsesResponse(&anthropicResp)
	return responsesResp, usage, nil
}
