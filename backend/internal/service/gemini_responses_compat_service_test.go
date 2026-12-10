package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// newGeminiResponsesFixture 创建原生 Google HTTP 假上游，不访问外网或共享数据。
func newGeminiResponsesFixture(status int, body string) (*GeminiMessagesCompatService, *geminiCompatHTTPUpstreamStub, *Account) {
	upstream := &geminiCompatHTTPUpstreamStub{response: &http.Response{
		StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)),
	}}
	return &GeminiMessagesCompatService{cfg: &config.Config{}, httpUpstream: upstream}, upstream, geminiCompatThinkingTestAccount()
}

// TestGeminiResponsesText 验证 Responses 请求使用 Google 原生接口并返回对应协议、模型与用量。
func TestGeminiResponsesText(t *testing.T) {
	for _, credential := range []string{AccountTypeAPIKey, AccountTypeOAuth} {
		t.Run(credential, func(t *testing.T) {
			svc, upstream, account := newGeminiResponsesFixture(200, `{"candidates":[{"content":{"parts":[{"text":"hello"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":3}}`)
			account.Type = credential
			if credential == AccountTypeOAuth {
				account.Credentials["access_token"] = "test-oauth-token"
				svc.tokenProvider = &GeminiTokenProvider{}
			}
			account.Credentials["model_mapping"] = map[string]any{"team-google": "gemini-4-carbon"}
			publicModel := "team-google"
			if credential == AccountTypeOAuth {
				// OAuth 沿用既有模型契约；通用分组别名由路由层先改写为原生模型。
				publicModel = "gemini-4-carbon"
			}
			body := []byte(`{"model":"team-google","input":"hi","max_output_tokens":512,"reasoning":{"effort":"high"},"include":["output.encrypted_content"]}`)
			body = []byte(strings.Replace(string(body), "team-google", publicModel, 1))
			c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)
			result, err := svc.ForwardAsResponses(context.Background(), c, account, body)
			require.NoError(t, err)
			require.Equal(t, 200, recorder.Code)
			require.Equal(t, "response", gjson.GetBytes(recorder.Body.Bytes(), "object").String())
			require.Equal(t, "hello", gjson.GetBytes(recorder.Body.Bytes(), "output.0.content.0.text").String())
			require.Equal(t, publicModel, result.Model)
			require.Equal(t, "gemini-4-carbon", result.UpstreamModel)
			require.Equal(t, 7, result.Usage.InputTokens)
			require.Equal(t, 3, result.Usage.OutputTokens)
			require.Contains(t, upstream.lastReq.URL.Path, "/v1beta/models/gemini-4-carbon:generateContent")
			require.Empty(t, upstream.lastReq.Header.Get("anthropic-version"))
			if credential == AccountTypeAPIKey {
				require.NotEmpty(t, upstream.lastReq.Header.Get("x-goog-api-key"))
			}
			if credential == AccountTypeOAuth {
				require.Equal(t, "Bearer test-oauth-token", upstream.lastReq.Header.Get("Authorization"))
			}
			sent, err := io.ReadAll(upstream.lastReq.Body)
			require.NoError(t, err)
			require.Equal(t, int64(512), gjson.GetBytes(sent, "generationConfig.maxOutputTokens").Int())
			require.Equal(t, "high", gjson.GetBytes(sent, "generationConfig.thinkingConfig.thinkingLevel").String())
			require.False(t, gjson.GetBytes(sent, "include").Exists())
		})
	}
}

// TestGeminiResponsesToolRoundTrip 验证命名空间工具调用和结果回传使用同一个调用 ID。
func TestGeminiResponsesToolRoundTrip(t *testing.T) {
	svc, upstream, account := newGeminiResponsesFixture(200, `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"workspace__lookup","args":{"path":"README.md"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2}}`)
	tools := `[{"type":"namespace","name":"workspace","tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}]}]`
	body := []byte(`{"model":"gemini-4-carbon-high","input":"Read README","tools":` + tools + `}`)
	c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)
	result, err := svc.ForwardAsResponses(context.Background(), c, account, body)
	require.NoError(t, err)
	require.NotNil(t, result)
	sent, err := io.ReadAll(upstream.lastReq.Body)
	require.NoError(t, err)
	require.Contains(t, string(sent), "workspace__lookup")
	call := gjson.GetBytes(recorder.Body.Bytes(), "output.0")
	require.Equal(t, "function_call", call.Get("type").String())
	require.Equal(t, "workspace", call.Get("namespace").String())
	require.Equal(t, "lookup", call.Get("name").String())
	require.NotEmpty(t, call.Get("call_id").String())
	output := map[string]any{"type": "function_call_output", "call_id": call.Get("call_id").String(), "output": "file contents"}
	followUp, err := json.Marshal(map[string]any{
		"model": "gemini-4-carbon-high", "tools": json.RawMessage(tools),
		"input": []any{map[string]any{"role": "user", "content": "Read README"}, json.RawMessage(call.Raw), output},
	})
	require.NoError(t, err)
	upstream.response.Body = io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"parts":[{"text":"done"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":1}}`))
	c, recorder = newAntigravityCompatContext(http.MethodPost, "/v1/responses", followUp)
	_, err = svc.ForwardAsResponses(context.Background(), c, account, followUp)
	require.NoError(t, err)
	sent, err = io.ReadAll(upstream.lastReq.Body)
	require.NoError(t, err)
	require.Contains(t, string(sent), "functionResponse")
	require.Contains(t, string(sent), "workspace__lookup")
	require.Contains(t, string(sent), "file contents")
	require.Equal(t, "done", gjson.GetBytes(recorder.Body.Bytes(), "output.0.content.0.text").String())
}

// TestGeminiResponsesStreamTools 验证流式工具生命周期、custom 输入和结束事件被还原。
func TestGeminiResponsesStreamTools(t *testing.T) {
	native := `data: {"candidates":[{"content":{"parts":[{"functionCall":{"name":"apply_patch","args":{"input":"patch text"}}},{"functionCall":{"name":"workspace__lookup","args":{"path":"README.md"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2}}

`
	svc, upstream, account := newGeminiResponsesFixture(200, native)
	body := []byte(`{"model":"gemini-4-carbon-high","stream":true,"input":"Edit file","tools":[{"type":"custom","name":"apply_patch","format":{"type":"text"}},{"type":"namespace","name":"workspace","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]}]}`)
	c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)
	result, err := svc.ForwardAsResponses(context.Background(), c, account, body)
	require.NoError(t, err)
	require.True(t, result.Stream)
	require.Equal(t, 5, result.Usage.InputTokens)
	require.Contains(t, upstream.lastReq.URL.String(), "streamGenerateContent")
	out := recorder.Body.String()
	require.Contains(t, out, "event: response.created")
	require.Contains(t, out, "event: response.completed")
	require.Contains(t, out, "response.custom_tool_call_input.done")
	require.Contains(t, out, `"input":"patch text"`)
	require.Contains(t, out, `"namespace":"workspace"`)
	require.NotContains(t, out, `"object":"chat.completion.chunk"`)
}

// TestGeminiResponsesRejectInvalidInput 验证无效请求在访问上游前被拒绝。
func TestGeminiResponsesRejectInvalidInput(t *testing.T) {
	for _, body := range []string{`{`, `{"input":"hi"}`, `{"model":"gemini-4-carbon-high","input":"hi","previous_response_id":"resp_other"}`} {
		t.Run(body, func(t *testing.T) {
			svc, upstream, account := newGeminiResponsesFixture(200, "unused")
			c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", []byte(body))
			_, err := svc.ForwardAsResponses(context.Background(), c, account, []byte(body))
			require.Error(t, err)
			require.Equal(t, http.StatusBadRequest, recorder.Code)
			require.Zero(t, upstream.calls)
		})
	}
}

// TestGeminiResponsesFailuresPreserveFailover 验证上游不可用、取消和流中断不会伪装成成功。
func TestGeminiResponsesFailuresPreserveFailover(t *testing.T) {
	body := []byte(`{"model":"gemini-4-carbon-high","input":"hi"}`)
	t.Run("provider unavailable", func(t *testing.T) {
		svc, upstream, account := newGeminiResponsesFixture(503, `{"error":{"message":"The gateway has no eligible provider for this request.","code":"no_available_provider"}}`)
		c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)
		result, err := svc.ForwardAsResponses(context.Background(), c, account, body)
		var failover *UpstreamFailoverError
		require.ErrorAs(t, err, &failover)
		require.Nil(t, result)
		require.Equal(t, 1, upstream.calls)
		require.Contains(t, string(failover.ResponseBody), "no_available_provider")
		require.Empty(t, recorder.Body.String())
	})
	t.Run("canceled", func(t *testing.T) {
		svc, upstream, account := newGeminiResponsesFixture(200, "unused")
		upstream.err = context.Canceled
		c, _ := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)
		_, err := svc.ForwardAsResponses(context.Background(), c, account, body)
		require.True(t, errors.Is(err, context.Canceled))
	})
	t.Run("truncated stream", func(t *testing.T) {
		svc, _, account := newGeminiResponsesFixture(200, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"partial\"}]}}]}\n\n")
		body := []byte(`{"model":"gemini-4-carbon-high","stream":true,"input":"hi"}`)
		c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)
		result, err := svc.ForwardAsResponses(context.Background(), c, account, body)
		require.ErrorContains(t, err, "finish reason")
		require.NotNil(t, result, "截断流的已观测用量须交回入口处理")
		require.NotContains(t, recorder.Body.String(), "response.completed")
	})
}

// TestGeminiResponsesCodeAssistAggregation 验证 OAuth 非流式客户端可聚合 Code Assist 的包装 SSE。
func TestGeminiResponsesCodeAssistAggregation(t *testing.T) {
	svc, upstream, account := newGeminiResponsesFixture(200, "data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"wrapped hello\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":7,\"candidatesTokenCount\":2}}}\n\n")
	account.Type = AccountTypeOAuth
	account.Credentials["access_token"] = "fake-code-assist-token"
	account.Credentials["project_id"] = "test-project"
	svc.tokenProvider = &GeminiTokenProvider{}
	body := []byte(`{"model":"gemini-4-carbon-high","input":"hi"}`)
	c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)
	result, err := svc.ForwardAsResponses(context.Background(), c, account, body)
	require.NoError(t, err)
	require.False(t, result.Stream)
	require.Equal(t, 7, result.Usage.InputTokens)
	require.Equal(t, "wrapped hello", gjson.GetBytes(recorder.Body.Bytes(), "output.0.content.0.text").String())
	require.Contains(t, upstream.lastReq.URL.String(), "/v1internal:streamGenerateContent?alt=sse")
	sent, err := io.ReadAll(upstream.lastReq.Body)
	require.NoError(t, err)
	require.Equal(t, "test-project", gjson.GetBytes(sent, "project").String())
	require.Equal(t, "gemini-4-carbon-high", gjson.GetBytes(sent, "model").String())
}

// TestGeminiResponsesSchemaAndCredentialErrors 验证结构化输出约束与错误请求不会被静默忽略。
func TestGeminiResponsesSchemaAndCredentialErrors(t *testing.T) {
	t.Run("JSON schema", func(t *testing.T) {
		svc, upstream, account := newGeminiResponsesFixture(200, `{"candidates":[{"content":{"parts":[{"text":"{}"}]},"finishReason":"STOP"}]}`)
		body := []byte(`{"model":"gemini-4-carbon","input":"hi","text":{"format":{"type":"json_schema","name":"result","schema":{"type":"object","properties":{"answer":{"type":"string"}}}}}}`)
		c, _ := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)
		_, err := svc.ForwardAsResponses(context.Background(), c, account, body)
		require.NoError(t, err)
		sent, err := io.ReadAll(upstream.lastReq.Body)
		require.NoError(t, err)
		require.Equal(t, "application/json", gjson.GetBytes(sent, "generationConfig.responseMimeType").String())
		require.Contains(t, string(sent), "answer")
	})
	t.Run("missing credential", func(t *testing.T) {
		svc, upstream, account := newGeminiResponsesFixture(200, "unused")
		delete(account.Credentials, "api_key")
		body := []byte(`{"model":"gemini-4-carbon","input":"hi"}`)
		c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)
		_, err := svc.ForwardAsResponses(context.Background(), c, account, body)
		require.Error(t, err)
		require.Equal(t, http.StatusBadGateway, recorder.Code)
		require.Zero(t, upstream.calls)
	})
}

// TestGeminiResponsesCodeAssistToolAggregation 验证分帧工具、后续正文和工具结果在非流式聚合中保留。
func TestGeminiResponsesCodeAssistToolAggregation(t *testing.T) {
	for _, withText := range []bool{false, true} {
		t.Run(map[bool]string{false: "two tools", true: "tool then text"}[withText], func(t *testing.T) {
			second := `{"functionCall":{"name":"apply_patch","args":{"input":"patch text"}}}`
			if withText {
				second = `{"text":"after tool"}`
			}
			frames := "data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":{\"name\":\"workspace__lookup\",\"args\":{\"path\":\"README.md\"}}}]}}]}}\n\n" +
				`data: {"response":{"candidates":[{"content":{"parts":[` + second + `]},"finishReason":"STOP"}]}}` + "\n\n" +
				"data: {\"response\":{\"usageMetadata\":{\"promptTokenCount\":7,\"candidatesTokenCount\":2}}}\n\n"
			svc, upstream, account := newGeminiResponsesFixture(200, frames)
			account.Type = AccountTypeOAuth
			account.Credentials["access_token"] = "fake-token"
			account.Credentials["project_id"] = "test-project"
			svc.tokenProvider = &GeminiTokenProvider{}
			tools := json.RawMessage(`[{"type":"namespace","name":"workspace","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]},{"type":"custom","name":"apply_patch","format":{"type":"text"}}]`)
			body, err := json.Marshal(map[string]any{"model": "gemini-4-carbon", "input": "edit", "tools": tools})
			require.NoError(t, err)
			c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)
			result, err := svc.ForwardAsResponses(context.Background(), c, account, body)
			require.NoError(t, err)
			require.False(t, result.Stream)
			require.Equal(t, "application/json", recorder.Header().Get("Content-Type"))
			require.NotContains(t, recorder.Body.String(), "event:")
			require.Equal(t, "completed", gjson.GetBytes(recorder.Body.Bytes(), "status").String())
			require.Equal(t, 7, result.Usage.InputTokens)
			outputs := gjson.GetBytes(recorder.Body.Bytes(), "output").Array()
			require.Len(t, outputs, 2)
			require.Equal(t, "lookup", outputs[0].Get("name").String())
			require.Equal(t, "workspace", outputs[0].Get("namespace").String())
			if withText {
				require.Equal(t, "after tool", outputs[1].Get("content.0.text").String())
				return
			}
			require.Equal(t, "custom_tool_call", outputs[1].Get("type").String())
			require.Equal(t, "patch text", outputs[1].Get("input").String())
			history := []any{map[string]any{"role": "user", "content": "edit"}}
			for _, call := range outputs {
				require.NotEmpty(t, call.Get("call_id").String())
				history = append(history, json.RawMessage(call.Raw))
			}
			for _, call := range outputs {
				typ := "function_call_output"
				if call.Get("type").String() == "custom_tool_call" {
					typ = "custom_tool_call_output"
				}
				history = append(history, map[string]any{"type": typ, "call_id": call.Get("call_id").String(), "output": "tool result"})
			}
			followUp, err := json.Marshal(map[string]any{"model": "gemini-4-carbon", "input": history, "tools": tools})
			require.NoError(t, err)
			upstream.response.Body = io.NopCloser(strings.NewReader("data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"all done\"}]},\"finishReason\":\"STOP\"}]}}\n\n"))
			c, recorder = newAntigravityCompatContext(http.MethodPost, "/v1/responses", followUp)
			_, err = svc.ForwardAsResponses(context.Background(), c, account, followUp)
			require.NoError(t, err)
			sent, err := io.ReadAll(upstream.lastReq.Body)
			require.NoError(t, err)
			require.Equal(t, 2, strings.Count(string(sent), `"functionResponse"`))
			require.Contains(t, string(sent), "workspace__lookup")
			require.Contains(t, string(sent), "apply_patch")
			require.Equal(t, "all done", gjson.GetBytes(recorder.Body.Bytes(), "output.0.content.0.text").String())
		})
	}
}

// TestGeminiResponsesCodeAssistRequiresTerminal 验证空流、截断和仅用量帧不会生成成功响应。
func TestGeminiResponsesCodeAssistRequiresTerminal(t *testing.T) {
	for name, frames := range map[string]string{"empty": "", "partial": "data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"partial\"}]}}]}}\n\n", "usage only": "data: {\"response\":{\"usageMetadata\":{\"promptTokenCount\":7,\"candidatesTokenCount\":2}}}\n\n"} {
		t.Run(name, func(t *testing.T) {
			svc, _, account := newGeminiResponsesFixture(200, frames)
			account.Type = AccountTypeOAuth
			account.Credentials["access_token"] = "fake-token"
			account.Credentials["project_id"] = "test-project"
			svc.tokenProvider = &GeminiTokenProvider{}
			body := []byte(`{"model":"gemini-4-carbon","input":"hi"}`)
			c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)
			_, err := svc.ForwardAsResponses(context.Background(), c, account, body)
			require.Error(t, err)
			require.Equal(t, http.StatusBadGateway, recorder.Code)
			require.NotContains(t, recorder.Body.String(), `"status":"completed"`)
			require.NotContains(t, recorder.Body.String(), "event:")
		})
	}
}

// TestGeminiResponsesToolChoice 验证工具选择约束被传给 Gemini，非法或不存在的工具在本地拒绝。
func TestGeminiResponsesToolChoice(t *testing.T) {
	tools := json.RawMessage(`[{"type":"function","name":"lookup","parameters":{"type":"object"}},{"type":"namespace","name":"workspace","tools":[{"type":"function","name":"read","parameters":{"type":"object"}}]},{"type":"custom","name":"apply_patch","format":{"type":"text"}}]`)
	for _, tc := range []struct {
		name    string // 场景名称。
		choice  string // 客户端工具选择 JSON。
		mode    string // 预期原生调用模式。
		allowed string // 指定函数的原生名称。
		invalid bool   // 是否应在请求上游前拒绝。
		noTools bool   // 是否省略工具列表。
	}{
		{name: "default"},
		{name: "null default", choice: `null`},
		{name: "required without tools", choice: `"required"`, invalid: true, noTools: true},
		{name: "auto", choice: `"auto"`, mode: "AUTO"},
		{name: "none", choice: `"none"`, mode: "NONE"},
		{name: "required", choice: `"required"`, mode: "ANY"},
		{name: "function", choice: `{"type":"function","name":"lookup"}`, mode: "ANY", allowed: "lookup"},
		{name: "namespace function", choice: `{"type":"function","namespace":"workspace","name":"read"}`, mode: "ANY", allowed: "workspace__read"},
		{name: "custom", choice: `{"type":"custom","name":"apply_patch"}`, mode: "ANY", allowed: "apply_patch"},
		{name: "missing function", choice: `{"type":"function","name":"absent"}`, invalid: true},
		{name: "empty function", choice: `{"type":"function","name":""}`, invalid: true},
		{name: "unsupported string", choice: `"sometimes"`, invalid: true},
		{name: "unsupported shape", choice: `{"type":"allowed_tools","mode":"required","tools":[]}`, invalid: true},
		{name: "namespace selector", choice: `{"type":"namespace","namespace":"workspace"}`, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, upstream, account := newGeminiResponsesFixture(200, `{"candidates":[{"content":{"parts":[{"text":"hi"}]},"finishReason":"STOP"}]}`)
			request := map[string]any{"model": "gemini-4-carbon", "input": "hi", "tools": tools}
			if tc.noTools {
				delete(request, "tools")
			}
			if tc.choice != "" {
				request["tool_choice"] = json.RawMessage(tc.choice)
			}
			body, err := json.Marshal(request)
			require.NoError(t, err)
			c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)
			_, err = svc.ForwardAsResponses(context.Background(), c, account, body)
			if tc.invalid {
				require.Error(t, err)
				require.Equal(t, http.StatusBadRequest, recorder.Code)
				require.Zero(t, upstream.calls)
				return
			}
			require.NoError(t, err)
			sent, err := io.ReadAll(upstream.lastReq.Body)
			require.NoError(t, err)
			require.Equal(t, tc.mode, gjson.GetBytes(sent, "toolConfig.functionCallingConfig.mode").String())
			require.Equal(t, tc.allowed, gjson.GetBytes(sent, "toolConfig.functionCallingConfig.allowedFunctionNames.0").String())
		})
	}
}

// TestGeminiResponsesRejectImageGeneration 验证原名和映射后的生图请求在访问上游前拒绝，普通工具声明不误拦。
func TestGeminiResponsesRejectImageGeneration(t *testing.T) {
	for _, tc := range []struct {
		name    string // 场景名称。
		model   string // 客户端请求的模型名。
		tools   string // 客户端工具声明 JSON。
		choice  string // 显式工具选择 JSON。
		mapped  bool   // 是否将公开别名映射到图片模型。
		allowed bool   // 普通请求是否应获准转发。
	}{
		{name: "native image", model: "gemini-3-pro-image"},
		{name: "mapped image", model: "team-image", mapped: true},
		{name: "native image tool", model: "gemini-4-carbon", tools: `[{"type":"image_generation"}]`},
		{name: "explicit image namespace", model: "gemini-4-carbon", tools: `[{"type":"namespace","name":"image_gen","tools":[{"type":"function","name":"imagegen","parameters":{"type":"object"}}]}]`, choice: `{"type":"function","namespace":"image_gen","name":"imagegen"}`},
		{name: "passive image namespace", model: "gemini-4-carbon", tools: `[{"type":"namespace","name":"image_gen","tools":[{"type":"function","name":"imagegen","parameters":{"type":"object"}}]}]`, allowed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, upstream, account := newGeminiResponsesFixture(200, `{"candidates":[{"content":{"parts":[{"text":"hi"}]},"finishReason":"STOP"}]}`)
			if tc.mapped {
				account.Credentials["model_mapping"] = map[string]any{tc.model: "gemini-3-pro-image"}
			}
			request := map[string]any{"model": tc.model, "input": "draw"}
			if tc.tools != "" {
				request["tools"] = json.RawMessage(tc.tools)
			}
			if tc.choice != "" {
				request["tool_choice"] = json.RawMessage(tc.choice)
			}
			body, err := json.Marshal(request)
			require.NoError(t, err)
			c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)
			_, err = svc.ForwardAsResponses(context.Background(), c, account, body)
			if tc.allowed {
				require.NoError(t, err)
				require.Equal(t, 1, upstream.calls)
				return
			}
			require.Error(t, err)
			require.Equal(t, http.StatusBadRequest, recorder.Code)
			require.Zero(t, upstream.calls)
		})
	}
}

// TestGeminiResponsesCachedUsage 验证 JSON 和 SSE 的缓存计费及客户端总输入口径一致。
func TestGeminiResponsesCachedUsage(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "JSON", true: "SSE"}[stream], func(t *testing.T) {
			native := `{"candidates":[{"content":{"parts":[{"text":"hi"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":20,"candidatesTokenCount":3}}`
			if stream {
				native = "data: " + native + "\n\n"
			}
			svc, _, account := newGeminiResponsesFixture(200, native)
			body, err := json.Marshal(map[string]any{"model": "gemini-4-carbon", "input": "hi", "stream": stream})
			require.NoError(t, err)
			c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)
			result, err := svc.ForwardAsResponses(context.Background(), c, account, body)
			require.NoError(t, err)
			require.Equal(t, 80, result.Usage.InputTokens)
			require.Equal(t, 20, result.Usage.CacheReadInputTokens)
			response := gjson.ParseBytes(recorder.Body.Bytes())
			if stream {
				for _, line := range strings.Split(recorder.Body.String(), "\n") {
					if strings.HasPrefix(line, "data:") {
						event := gjson.Parse(strings.TrimSpace(strings.TrimPrefix(line, "data:")))
						if event.Get("type").String() == "response.completed" {
							response = event.Get("response")
						}
					}
				}
			}
			require.Equal(t, int64(100), response.Get("usage.input_tokens").Int())
			require.Equal(t, int64(20), response.Get("usage.input_tokens_details.cached_tokens").Int())
			require.Equal(t, int64(103), response.Get("usage.total_tokens").Int())
		})
	}
}

// TestGeminiResponsesCodeAssistCustomToolContinuation 验证非流式 SSE 聚合后的 custom 工具可缓存续接，并保持租户隔离。
func TestGeminiResponsesCodeAssistCustomToolContinuation(t *testing.T) {
	const first = "data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":{\"name\":\"apply_patch\",\"args\":{\"input\":\"patch text\"}}}]},\"finishReason\":\"STOP\"}]}}\n\n"
	svc, upstream, account := newGeminiResponsesFixture(http.StatusOK, first)
	account.Type = AccountTypeOAuth
	account.Credentials["access_token"] = "fake-token"
	account.Credentials["project_id"] = "test-project"
	svc.tokenProvider = &GeminiTokenProvider{}
	const tools = `[{"type":"custom","name":"apply_patch","format":{"type":"text"}},{"type":"web_search"}]`
	body := []byte(`{"model":"gemini-4-carbon","input":"edit","tools":` + tools + `}`)
	c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)
	SetOpenAIHTTPResponseOwner(c, 70, 700)
	_, err := svc.ForwardAsResponses(context.Background(), c, account, body)
	require.NoError(t, err)
	call := gjson.GetBytes(recorder.Body.Bytes(), "output.0")
	require.Equal(t, "custom_tool_call", call.Get("type").String())
	require.Equal(t, "patch text", call.Get("input").String())
	responseID := gjson.GetBytes(recorder.Body.Bytes(), "id").String()
	require.NotEmpty(t, responseID)
	followUp, err := json.Marshal(map[string]any{
		"model": "gemini-4-carbon", "previous_response_id": responseID, "tools": json.RawMessage(tools),
		"input": []map[string]any{{"type": "custom_tool_call_output", "call_id": call.Get("call_id").String(), "output": "applied"}},
	})
	require.NoError(t, err)
	c, recorder = newAntigravityCompatContext(http.MethodPost, "/v1/responses", followUp)
	SetOpenAIHTTPResponseOwner(c, 71, 701)
	_, err = svc.ForwardAsResponses(context.Background(), c, account, followUp)
	require.Error(t, err)
	require.Equal(t, "previous_response_not_found", gjson.GetBytes(recorder.Body.Bytes(), "error.code").String())
	require.Equal(t, 1, upstream.calls)
	upstream.response.Body = io.NopCloser(strings.NewReader("data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"done\"}]},\"finishReason\":\"STOP\"}]}}\n\n"))
	c, recorder = newAntigravityCompatContext(http.MethodPost, "/v1/responses", followUp)
	SetOpenAIHTTPResponseOwner(c, 70, 700)
	_, err = svc.ForwardAsResponses(context.Background(), c, account, followUp)
	require.NoError(t, err)
	sent, err := io.ReadAll(upstream.lastReq.Body)
	require.NoError(t, err)
	require.Contains(t, string(sent), `"functionResponse"`)
	require.Contains(t, string(sent), "apply_patch")
	require.Contains(t, string(sent), "applied")
	require.NotContains(t, string(sent), "googleSearch")
	require.Equal(t, "done", gjson.GetBytes(recorder.Body.Bytes(), "output.0.content.0.text").String())
}

// TestGeminiResponsesKeepsExplicitOutputLimit 验证 Gemini 原生思考配置不会继承 Anthropic 的预算补偿而放大显式输出上限。
func TestGeminiResponsesKeepsExplicitOutputLimit(t *testing.T) {
	for _, model := range []string{"gemini-3.1-pro", "gemini-4-carbon", "gemini-4-hydrogen"} {
		t.Run(model, func(t *testing.T) {
			svc, upstream, account := newGeminiResponsesFixture(http.StatusOK, `{"candidates":[{"content":{"parts":[{"text":"hi"}]},"finishReason":"STOP"}]}`)
			body, err := json.Marshal(map[string]any{"model": model, "input": "hi", "max_output_tokens": 512, "reasoning": map[string]any{"effort": "high"}})
			require.NoError(t, err)
			c, _ := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)
			_, err = svc.ForwardAsResponses(context.Background(), c, account, body)
			require.NoError(t, err)
			sent, err := io.ReadAll(upstream.lastReq.Body)
			require.NoError(t, err)
			require.Equal(t, int64(512), gjson.GetBytes(sent, "generationConfig.maxOutputTokens").Int())
			require.Equal(t, "high", gjson.GetBytes(sent, "generationConfig.thinkingConfig.thinkingLevel").String())
		})
	}
}
