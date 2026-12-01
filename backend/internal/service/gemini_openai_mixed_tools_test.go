package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// TestGeminiResponsesMixedSearchTools 验证混合工具时只移除内置搜索，保留客户端工具、选择约束和原请求。
func TestGeminiResponsesMixedSearchTools(t *testing.T) {
	const function = `{"type":"function","name":"web_search","description":"Search through the client","parameters":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}}`
	const nativeResponse = `{"candidates":[{"content":{"parts":[{"text":"你好"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":2}}`
	cases := []struct {
		name      string   // 测试场景。
		tools     string   // 客户端工具声明。
		choice    string   // 客户端工具选择。
		functions []string // 上游应保留的客户端函数。
		search    bool     // 是否应保留原生搜索。
		mode      string   // 上游函数调用模式。
		allowed   string   // 上游限定的函数名称。
	}{
		{name: "no tools"},
		{name: "empty tools", tools: `[]`},
		{name: "search only", tools: `[{"type":"web_search"}]`, search: true},
		{name: "search only disabled", tools: `[{"type":"web_search"}]`, choice: `"none"`, mode: "NONE"},
		{name: "preview search only disabled", tools: `[{"type":"web_search_preview"}]`, choice: `"none"`, mode: "NONE"},
		{name: "preview search only", tools: `[{"type":"web_search_preview"}]`, search: true},
		{name: "client search function", tools: "[" + function + "]", functions: []string{"web_search"}},
		{name: "mixed default", tools: "[" + function + `,{"type":"web_search"}]`, functions: []string{"web_search"}},
		{name: "mixed auto", tools: "[" + function + `,{"type":"web_search"}]`, choice: `"auto"`, functions: []string{"web_search"}, mode: "AUTO"},
		{name: "mixed none", tools: "[" + function + `,{"type":"web_search"}]`, choice: `"none"`, functions: []string{"web_search"}, mode: "NONE"},
		{name: "mixed required", tools: "[" + function + `,{"type":"web_search"}]`, choice: `"required"`, functions: []string{"web_search"}, mode: "ANY"},
		{name: "mixed named function", tools: "[" + function + `,{"type":"web_search"}]`, choice: `{"type":"function","name":"web_search"}`, functions: []string{"web_search"}, mode: "ANY", allowed: "web_search"},
		{
			name:      "namespace custom and repeated native search",
			tools:     `[{"type":"web_search"},{"type":"namespace","name":"workspace","tools":[{"type":"function","name":"read","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}]},{"type":"custom","name":"apply_patch","format":{"type":"text"}},{"type":"web_search_preview"},` + function + "]",
			choice:    `{"type":"function","namespace":"workspace","name":"read"}`,
			functions: []string{"workspace__read", "apply_patch", "web_search"}, mode: "ANY", allowed: "workspace__read",
		},
	}
	for _, stream := range []bool{false, true} {
		transport := "json"
		if stream {
			transport = "sse"
		}
		for _, tc := range cases {
			t.Run(transport+"/"+tc.name, func(t *testing.T) {
				response := nativeResponse
				if stream {
					response = "data: " + response + "\n\n"
				}
				svc, upstream, account := newGeminiResponsesFixture(http.StatusOK, response)
				request := map[string]any{
					"model": "gemini-4-neon-low", "input": "你好", "stream": stream,
					"instructions": "You are an AI agent. Keep the workspace rules.", "max_output_tokens": 512,
				}
				if tc.tools != "" {
					request["tools"] = json.RawMessage(tc.tools)
				}
				if tc.choice != "" {
					request["tool_choice"] = json.RawMessage(tc.choice)
				}
				body, err := json.Marshal(request)
				require.NoError(t, err)
				originalBody := string(body)
				c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)
				result, err := svc.ForwardAsResponses(context.Background(), c, account, body)
				require.NoError(t, err)
				require.Equal(t, http.StatusOK, recorder.Code)
				require.NotNil(t, result)
				sent, err := io.ReadAll(upstream.lastReq.Body)
				require.NoError(t, err)
				var functions []string
				hasSearch := false
				gjson.GetBytes(sent, "tools").ForEach(func(_, tool gjson.Result) bool {
					hasSearch = hasSearch || tool.Get("googleSearch").Exists() || tool.Get("google_search").Exists()
					tool.Get("functionDeclarations").ForEach(func(_, declaration gjson.Result) bool {
						functions = append(functions, declaration.Get("name").String())
						return true
					})
					return true
				})
				require.Equal(t, tc.functions, functions)
				require.Equal(t, tc.search, hasSearch, "client functions and native search must not be sent together")
				require.Equal(t, tc.mode, gjson.GetBytes(sent, "toolConfig.functionCallingConfig.mode").String())
				require.Equal(t, tc.allowed, gjson.GetBytes(sent, "toolConfig.functionCallingConfig.allowedFunctionNames.0").String())
				require.Equal(t, int64(512), gjson.GetBytes(sent, "generationConfig.maxOutputTokens").Int())
				require.Equal(t, request["instructions"], gjson.GetBytes(sent, "systemInstruction.parts.0.text").String())
				require.Equal(t, "你好", gjson.GetBytes(sent, "contents.0.parts.0.text").String())
				require.Equal(t, originalBody, string(body), "原请求必须保留完整声明供重试和换号复用")
				if stream {
					require.Contains(t, recorder.Body.String(), "event: response.completed")
				} else {
					require.Equal(t, "你好", gjson.GetBytes(recorder.Body.Bytes(), "output.0.content.0.text").String())
				}
			})
		}
	}
}
