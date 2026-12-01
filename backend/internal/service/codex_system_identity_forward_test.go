//go:build unit

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/antigravity"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// TestNonOpenAICodexIdentityForward 验证实际转发仅隔离非 GPT，GPT 经直连或 API Key 均保留身份及业务文本。
func TestNonOpenAICodexIdentityForward(t *testing.T) {
	const identity = "You are Codex, an agent based on GPT-5."
	const rest = "\n\nKeep all workspace rules and tool instructions.\n\n" + codexDesktopIdentityContext
	const neutralRest = "\n\nKeep all workspace rules and tool instructions.\n\n" + neutralDesktopIdentityContext
	cases := []struct {
		name             string // 转发场景。
		platform         string // 已选账号平台。
		model            string // 映射后的上游模型。
		upstreamProtocol string // 账号配置的上游协议。
		accountType      string // 凭据类型，用于区分直连 Codex 与 API Key。
		want             string // 上游系统身份。
	}{
		{"direct Codex OAuth", PlatformOpenAI, "gpt-6.2-sol", APIProtocolResponses, AccountTypeOAuth, identity},
		{"direct Codex SetupToken", PlatformOpenAI, "gpt-5.5", APIProtocolResponses, AccountTypeSetupToken, identity},
		{"OpenAI API Key", PlatformOpenAI, "gpt-6.2-sol", APIProtocolResponses, AccountTypeAPIKey, identity},
		{"unknown direct alias", PlatformOpenAI, "private-codex", APIProtocolResponses, AccountTypeOAuth, "You are an AI agent."},
		{"unknown relay alias", PlatformOpenAI, "private-model", APIProtocolResponses, AccountTypeAPIKey, "You are an AI agent."},
		{"Gemini through OpenAI relay", PlatformOpenAI, "gemini-4-carbon-high", APIProtocolResponses, AccountTypeAPIKey, "You are an AI agent."},
		{"Grok through OpenAI relay", PlatformOpenAI, "grok-4.7", APIProtocolResponses, AccountTypeAPIKey, "You are an AI agent."},
		{"Grok", PlatformGrok, "grok-4.7", APIProtocolResponses, AccountTypeAPIKey, "You are an AI agent."},
		{"DeepSeek native Responses", PlatformDeepseek, "deepseek-v4-pro", APIProtocolResponses, AccountTypeAPIKey, "You are an AI agent."},
		{"Kimi native Responses", PlatformKimi, "k3.1-pro", APIProtocolResponses, AccountTypeAPIKey, "You are an AI agent."},
		{"MiniMax native Responses", PlatformMiniMax, "MiniMax-M2.7", APIProtocolResponses, AccountTypeAPIKey, "You are an AI agent."},
		{"GLM raw Chat", PlatformZhipu, "glm-5", APIProtocolChatCompletions, AccountTypeAPIKey, "You are an AI agent."},
		{"Kimi native Anthropic", PlatformKimi, "k3.1-pro", APIProtocolAnthropic, AccountTypeAPIKey, "You are an AI agent."},
		{"Claude", PlatformAnthropic, "claude-sonnet-4-6", APIProtocolAnthropic, AccountTypeAPIKey, "You are an AI agent."},
	}
	for _, protocol := range []string{"responses", "chat/completions"} {
		for _, tc := range cases {
			t.Run(protocol+"/"+tc.name, func(t *testing.T) {
				// 请求名故意带 Gemini 前缀，必须以映射后的目标模型决定是否改写，不受账号类型影响。
				const publicModel = "gemini-public-alias"
				account := rawChatCompletionsTestAccount()
				account.Platform = tc.platform
				account.Type = tc.accountType
				account.Credentials["access_token"] = "test-codex-token"
				account.Credentials["model_mapping"] = map[string]any{publicModel: tc.model}
				account.Credentials["api_protocol"] = tc.upstreamProtocol
				request := map[string]any{"model": publicModel, "stream": false}
				function := map[string]any{"name": "echo", "description": identity, "parameters": map[string]any{"type": "object"}}
				if protocol == "responses" {
					request["instructions"] = identity + rest
					request["input"] = []any{map[string]any{"role": "user", "content": identity}}
					function["type"] = "function"
					request["tools"] = []any{function}
				} else {
					request["messages"] = []any{map[string]any{"role": "system", "content": identity + rest}, map[string]any{"role": "user", "content": identity}}
					request["tools"] = []any{map[string]any{"type": "function", "function": function}}
				}
				body, err := json.Marshal(request)
				require.NoError(t, err)
				original := string(body)
				upstream := instructionsEchoUpstream("null")
				switch tc.upstreamProtocol {
				case APIProtocolAnthropic:
					upstream.resp = nativeAnthropicStreamResponse()
				}
				if tc.upstreamProtocol == APIProtocolChatCompletions || (tc.platform == PlatformGrok && protocol == "chat/completions") {
					responseBody, marshalErr := json.Marshal(map[string]any{
						"id": "chat_test", "object": "chat.completion", "choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "OK"}, "finish_reason": "stop"}},
						"usage": map[string]any{"prompt_tokens": 2, "completion_tokens": 1},
					})
					require.NoError(t, marshalErr)
					upstream.resp = &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(responseBody)))}
				}
				c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/"+protocol, body)
				if tc.platform == PlatformAnthropic {
					svc := &GatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
					if protocol == "responses" {
						_, err = svc.ForwardAsResponses(context.Background(), c, account, body, nil)
					} else {
						_, err = svc.ForwardAsChatCompletions(context.Background(), c, account, body, nil)
					}
				} else {
					svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
					if protocol == "responses" {
						_, err = svc.Forward(context.Background(), c, account, body)
					} else {
						_, err = svc.ForwardAsChatCompletions(context.Background(), c, account, body, "", "")
					}
				}
				require.NoError(t, err, recorder.Body.String())
				require.Equal(t, http.StatusOK, recorder.Code)
				require.NotEmpty(t, upstream.lastBody)
				sent := gjson.ParseBytes(upstream.lastBody)
				system := sent.Get("instructions").String()
				// Chat→Responses 允许把系统消息保留在 input，而不是提升到 instructions。
				if system == "" {
					for _, message := range sent.Get("input").Array() {
						if role := message.Get("role").String(); role != "system" && role != "developer" {
							continue
						}
						content := message.Get("content")
						if content.Type == gjson.String {
							system = content.String()
						} else {
							system = content.Get("0.text").String()
						}
						break
					}
				}
				if tc.upstreamProtocol == APIProtocolAnthropic {
					system = sent.Get("system").String()
					if sent.Get("system").IsArray() {
						system = sent.Get("system.0.text").String()
					}
				} else if sent.Get("messages").IsArray() {
					system = sent.Get("messages.0.content").String()
				}
				want := tc.want + rest
				if tc.want != identity {
					want = tc.want + neutralRest + "\n\n" + antigravity.CodexIdentityIsolationInstruction
				}
				require.Equal(t, want, system)
				require.Contains(t, string(upstream.lastBody), identity, "用户消息和工具说明必须保留")
				require.Equal(t, original, string(body), "换号重试不得复用已修改的原请求")
			})
		}
	}
}

// TestNonOpenAICodexIdentityCompact 验证 compact 全局兜底和专用映射在两种转发模式下决定最终归属。
func TestNonOpenAICodexIdentityCompact(t *testing.T) {
	const identity = "You are Codex, an agent based on GPT-5."
	for _, passthrough := range []bool{false, true} {
		for _, accountRule := range []bool{false, true} {
			for _, target := range []string{"gpt-5.5", "gemini-4-carbon-high"} {
				name := fmt.Sprintf("passthrough=%v/accountRule=%v/%s", passthrough, accountRule, target)
				t.Run(name, func(t *testing.T) {
					account := rawChatCompletionsTestAccount()
					ordinary := "gemini-4-neon-low"
					if target == "gemini-4-carbon-high" {
						ordinary = "gpt-6.2-sol"
					}
					account.Credentials["model_mapping"] = map[string]any{"team-model": ordinary}
					account.Extra = map[string]any{"openai_passthrough": passthrough}
					cfg := rawChatCompletionsTestConfig()
					cfg.Gateway.OpenAICompactModel = target
					if accountRule {
						cfg.Gateway.OpenAICompactModel = ordinary
						account.Credentials["compact_model_mapping"] = map[string]any{"team-model": target}
					}
					request, err := json.Marshal(map[string]any{"model": "team-model", "instructions": identity, "input": []any{}, "stream": false})
					require.NoError(t, err)
					response, err := json.Marshal(map[string]any{"id": "resp_compact_identity", "object": "response", "status": "completed", "model": target, "output": []any{}, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}})
					require.NoError(t, err)
					upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(response)))}}
					svc := &OpenAIGatewayService{cfg: cfg, httpUpstream: upstream}
					c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses/compact", request)
					_, err = svc.Forward(context.Background(), c, account, request)
					require.NoError(t, err, recorder.Body.String())
					require.Equal(t, target, gjson.GetBytes(upstream.lastBody, "model").String())
					want := identity
					if target == "gemini-4-carbon-high" {
						want = "You are an AI agent.\n\n" + antigravity.CodexIdentityIsolationInstruction
					}
					require.Equal(t, want, gjson.GetBytes(upstream.lastBody, "instructions").String())
					require.Equal(t, identity, gjson.GetBytes(request, "instructions").String())
				})
			}
		}
	}
}

// TestCodexIdentityUnknownCompact 验证 compact 的账号规则与全局兜底均不能让未知模型继承客户端身份。
func TestCodexIdentityUnknownCompact(t *testing.T) {
	const identity = "You are Codex, a coding agent."
	for _, accountRule := range []bool{false, true} {
		for _, model := range []string{"private-codex", "gpt-6.2-sol"} {
			t.Run(fmt.Sprintf("accountRule=%v/%s", accountRule, model), func(t *testing.T) {
				account := rawChatCompletionsTestAccount()
				account.Type = AccountTypeOAuth
				account.Credentials["access_token"] = "test-codex-token"
				account.Credentials["model_mapping"] = map[string]any{"team-model": "gemini-4-neon-low"}
				cfg := rawChatCompletionsTestConfig()
				cfg.Gateway.OpenAICompactModel = model
				if accountRule {
					cfg.Gateway.OpenAICompactModel = "gpt-6.2-sol"
					account.Credentials["compact_model_mapping"] = map[string]any{"team-model": model}
				}
				request, err := json.Marshal(map[string]any{"model": "team-model", "instructions": identity + "\n\n" + codexDesktopIdentityContext, "input": []any{}, "stream": false})
				require.NoError(t, err)
				upstream := instructionsEchoUpstream("null")
				svc := &OpenAIGatewayService{cfg: cfg, httpUpstream: upstream}
				c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses/compact", request)
				_, err = svc.Forward(context.Background(), c, account, request)
				require.NoError(t, err, recorder.Body.String())
				want := identity + "\n\n" + codexDesktopIdentityContext
				if model == "private-codex" {
					want = "You are an AI agent.\n\n" + neutralDesktopIdentityContext + "\n\n" + antigravity.CodexIdentityIsolationInstruction
				}
				require.Equal(t, want, gjson.GetBytes(upstream.lastBody, "instructions").String())
			})
		}
	}
}
