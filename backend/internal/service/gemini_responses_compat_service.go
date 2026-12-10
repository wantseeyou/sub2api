package service

import (
	"context"
	"encoding/json"
	"errors"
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

type geminiOpenAIProtocol int

const (
	geminiOpenAIProtocolChatCompletions geminiOpenAIProtocol = iota
	geminiOpenAIProtocolResponses
)

// geminiOpenAIForwardOptions 保存 Gemini 兼容转发的出口协议、工具还原与续链存储约束。
type geminiOpenAIForwardOptions struct {
	protocol           geminiOpenAIProtocol                 // 客户端所需的 OpenAI 协议。
	responseFormat     json.RawMessage                      // 客户端的结构化输出约束。
	includeUsage       bool                                 // Chat 流是否额外输出用量分片。
	clientToolMapping  apicompat.ResponsesClientToolMapping // 客户端工具名与原生函数的双向映射。
	storeResponseState bool                                 // 是否缓存完成响应供后续 previous_response_id 使用。
	resolvedInputItems []json.RawMessage                    // 已完成租户校验并拼接的原始客户端历史。
	eventSink          func(apicompat.ResponsesStreamEvent) // 非空时只聚合事件，不向非流式客户端写入 SSE。
}

// ForwardAsResponses 转发 Gemini 原生 Responses 请求，并在默认启用 store 时按租户缓存和回放续链历史。
func (s *GeminiMessagesCompatService) ForwardAsResponses(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
) (*ForwardResult, error) {
	startTime := time.Now()
	if account == nil || account.Platform != PlatformGemini {
		return nil, s.writeGeminiResponsesError(c, http.StatusBadRequest, "invalid_request_error", "", "", "Gemini account required")
	}

	normalizedBody, normalized, err := normalizeOpenAIResponsesLegacyIngressWithConfig(s.cfg, body)
	if err != nil {
		return nil, s.writeGeminiResponsesError(c, http.StatusBadRequest, "invalid_request_error", "", "", err.Error())
	}
	if normalized {
		body = normalizedBody
	}

	// 被动声明 image_gen namespace 不代表生图，只有显式选择才拒绝。
	if IsExplicitImageGenerationIntent(openAIResponsesEndpoint, "", body) {
		return nil, s.writeGeminiResponsesError(c, http.StatusBadRequest, "invalid_request_error", "", "", "Gemini Responses does not support image generation; use the images endpoint")
	}
	if err := validateGeminiResponsesToolChoice(body); err != nil {
		return nil, s.writeGeminiResponsesError(c, http.StatusBadRequest, "invalid_request_error", "", "tool_choice", err.Error())
	}
	resolvedBody, resolvedInputItems, shouldStore, prevID, err := s.resolveGeminiResponsesPreviousHistory(ctx, c, body)
	if err != nil {
		if errors.Is(err, ErrGeminiResponsesStateNotFound) {
			return nil, s.writeGeminiResponsesError(
				c,
				http.StatusBadRequest,
				"invalid_request_error",
				"previous_response_not_found",
				"previous_response_id",
				fmt.Sprintf("Previous response with id %q not found.", prevID),
			)
		}
		if prevID != "" {
			return nil, s.writeGeminiResponsesError(c, http.StatusServiceUnavailable, "api_error", "server_error", "", "Failed to load previous response state")
		}
		return nil, s.writeGeminiResponsesError(c, http.StatusBadRequest, "invalid_request_error", "", "", err.Error())
	}

	adaptedBody, clientToolMapping, err := adaptResponsesClientToolsForAnthropic(resolvedBody)
	if err != nil {
		return nil, s.writeGeminiResponsesError(c, http.StatusBadRequest, "invalid_request_error", "", "", err.Error())
	}

	var responsesReq apicompat.ResponsesRequest
	if err := json.Unmarshal(adaptedBody, &responsesReq); err != nil {
		return nil, s.writeGeminiResponsesError(c, http.StatusBadRequest, "invalid_request_error", "", "", "Failed to parse request body")
	}
	if strings.TrimSpace(responsesReq.Model) == "" {
		return nil, s.writeGeminiResponsesError(c, http.StatusBadRequest, "invalid_request_error", "", "model", "model is required")
	}

	originalModel := responsesReq.Model
	clientStream := responsesReq.Stream

	anthropicReq, err := apicompat.ResponsesToAnthropicRequest(&responsesReq)
	if err != nil {
		return nil, s.writeGeminiResponsesError(c, http.StatusBadRequest, "invalid_request_error", "", "", err.Error())
	}
	// Gemini 自行解释 thinkingLevel/budget，不能继承 Anthropic max_tokens > budget 的兼容补偿。
	if responsesReq.MaxOutputTokens != nil && *responsesReq.MaxOutputTokens > 0 {
		anthropicReq.MaxTokens = *responsesReq.MaxOutputTokens
	}
	anthropicReq.Stream = clientStream

	claudeBody, err := json.Marshal(anthropicReq)
	if err != nil {
		return nil, fmt.Errorf("marshal responses compat request: %w", err)
	}

	var responseFormat json.RawMessage
	if responsesReq.Text != nil {
		// 复用既有格式转换，避免漏掉 JSON schema 的 name、strict 等约束。
		chat, err := apicompat.ResponsesToChatCompletionsRequest(&responsesReq)
		if err != nil {
			return nil, s.writeGeminiResponsesError(c, http.StatusBadRequest, "invalid_request_error", "", "text.format", err.Error())
		}
		responseFormat = chat.ResponseFormat
	}

	return s.forwardClaudeBodyAsOpenAI(ctx, c, account, claudeBody, originalModel, clientStream, startTime, geminiOpenAIForwardOptions{
		protocol:           geminiOpenAIProtocolResponses,
		responseFormat:     responseFormat,
		clientToolMapping:  clientToolMapping,
		storeResponseState: shouldStore,
		resolvedInputItems: resolvedInputItems,
	})
}

// geminiResponseToResponses 转换 Gemini 正文、工具、搜索引用和实际用量。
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
	// Claude 普通输入不含缓存，Responses 总输入包含缓存；JSON 与 SSE 必须采用同一口径。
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

	if groundingInfo := extractGeminiGroundingMetadata(geminiResp); groundingInfo != nil {
		var fullText strings.Builder
		for _, item := range responsesResp.Output {
			if item.Type != "message" {
				continue
			}
			for _, part := range item.Content {
				if part.Type == "output_text" && !strings.HasPrefix(part.Text, "![image](data:") {
					_, _ = fullText.WriteString(part.Text)
				}
			}
		}
		if annotations := geminiGroundingToResponsesAnnotations(groundingInfo, fullText.String()); len(annotations) > 0 {
			attached := false
			for i := range responsesResp.Output {
				if responsesResp.Output[i].Type != "message" {
					continue
				}
				for j := range responsesResp.Output[i].Content {
					part := &responsesResp.Output[i].Content[j]
					if part.Type == "output_text" && !strings.HasPrefix(part.Text, "![image](data:") {
						part.Annotations = annotations
						attached = true
						break
					}
				}
				if attached {
					break
				}
			}
		}
		if wsItems := geminiGroundingToResponsesWebSearchItems(groundingInfo); len(wsItems) > 0 {
			responsesResp.Output = append(wsItems, responsesResp.Output...)
		}
	}

	return responsesResp, usage, nil
}

// writeGeminiResponsesJSON 还原客户端工具并在交付结果前保存同租户可续接的历史。
func (s *GeminiMessagesCompatService) writeGeminiResponsesJSON(
	ctx context.Context,
	c *gin.Context,
	responsesResp *apicompat.ResponsesResponse,
	opts geminiOpenAIForwardOptions,
) error {
	respBytes, err := json.Marshal(responsesResp)
	if err != nil {
		return s.writeGeminiResponsesError(c, http.StatusBadGateway, "upstream_error", "upstream_error", "", "Failed to marshal response")
	}
	restored, changed, restoreErr := apicompat.RestoreResponsesClientToolPayload(respBytes, opts.clientToolMapping)
	if restoreErr != nil {
		return fmt.Errorf("restore Gemini Responses client tools: %w", restoreErr)
	}
	if changed {
		respBytes = restored
		if opts.storeResponseState {
			var restoredResp apicompat.ResponsesResponse
			if err := json.Unmarshal(respBytes, &restoredResp); err != nil {
				return fmt.Errorf("decode restored Gemini Responses response: %w", err)
			}
			responsesResp = &restoredResp
		}
	}

	if opts.storeResponseState && responsesResp != nil {
		s.saveGeminiResponsesState(ctx, c, responsesResp.ID, opts.resolvedInputItems, responsesResp.Output)
	}
	c.Data(http.StatusOK, "application/json", respBytes)
	return nil
}

// writeGeminiResponsesError 输出带字段定位和稳定错误码的 Responses 错误。
func (s *GeminiMessagesCompatService) writeGeminiResponsesError(c *gin.Context, status int, errType, code, param, message string) error {
	MarkResponseCommitted(c)
	errBody := gin.H{
		"type":    errType,
		"message": message,
	}
	if code != "" {
		errBody["code"] = code
	} else if errType != "" {
		errBody["code"] = errType
	}
	if param != "" {
		errBody["param"] = param
	}
	c.JSON(status, gin.H{
		"error": errBody,
	})
	return fmt.Errorf("%s", message)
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

// handleGeminiResponsesNonStreamingResponse 用完整工具流状态机聚合 Code Assist SSE，终态确认后再写 JSON 并缓存历史。
func (s *GeminiMessagesCompatService) handleGeminiResponsesNonStreamingResponse(ctx context.Context, c *gin.Context, resp *http.Response, startTime time.Time, model string, isOAuth bool, opts geminiOpenAIForwardOptions) (*ClaudeUsage, error) {
	var response *apicompat.ResponsesResponse
	streamOpts := opts
	// 聚合过程不提交 SSE、不提前保存未经客户端工具还原的历史；JSON 出口统一还原和持久化。
	streamOpts.storeResponseState = false
	streamOpts.eventSink = func(event apicompat.ResponsesStreamEvent) {
		if event.Type == "response.completed" || event.Type == "response.incomplete" {
			response = event.Response
		}
	}
	stream, err := s.handleOpenAIStreamingResponseFromGemini(ctx, c, resp, startTime, model, isOAuth, streamOpts)
	var usage *ClaudeUsage
	if stream != nil {
		usage = stream.usage
	}
	if err != nil || response == nil {
		return usage, s.writeGeminiResponsesError(c, http.StatusBadGateway, "upstream_error", "upstream_error", "", "Gemini upstream stream ended before a complete response")
	}
	responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	return usage, s.writeGeminiResponsesJSON(ctx, c, response, opts)
}
