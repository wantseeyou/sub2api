package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/antigravity"
	coderws "github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// codexIdentityWSJSONConn 让同一帧记录器同时覆盖池化的 JSON 写入和透传的帧写入。
type codexIdentityWSJSONConn struct {
	*stagedPassthroughConn // 通过通道同步记录请求和发送响应的假连接。
}

// WriteJSON 将池化转发的请求写入已有帧通道，供测试验证实际发出的正文。
func (c *codexIdentityWSJSONConn) WriteJSON(ctx context.Context, value any) error {
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return c.WriteFrame(ctx, coderws.MessageText, payload)
}

// TestNonOpenAICodexIdentityWebSocket 验证池化和透传模式首轮、缺省模型续轮及切换模型时的身份处理。
func TestNonOpenAICodexIdentityWebSocket(t *testing.T) {
	const identity = "You are Codex, an agent based on GPT-5."
	const rest = "\n\nKeep all workspace rules.\n\n" + codexDesktopIdentityContext
	const neutralRest = "\n\nKeep all workspace rules.\n\n" + neutralDesktopIdentityContext
	for _, mode := range []string{OpenAIWSIngressModeCtxPool, OpenAIWSIngressModePassthrough} {
		for _, accountType := range []string{AccountTypeAPIKey, AccountTypeOAuth, AccountTypeSetupToken} {
			for _, model := range []string{"gemini-4-carbon-high", "gpt-6.2-sol", "private-model", "private-codex"} {
				t.Run(mode+"/"+accountType+"/"+model, func(t *testing.T) {
					controlCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()
					upstream := newStagedPassthroughConn()
					cfg := passthroughLifecycleConfig()
					cfg.Gateway.OpenAIWS.OAuthEnabled = true
					cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 5
					cfg.Gateway.OpenAIWS.IngressInterTurnIdleTimeoutSeconds = 3
					cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 1
					cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 1
					svc := newPassthroughLifecycleService(cfg, upstream)
					if mode == OpenAIWSIngressModeCtxPool {
						pool := newOpenAIWSConnPool(cfg)
						pool.setClientDialerForTest(&stagedPassthroughDialer{conn: &codexIdentityWSJSONConn{stagedPassthroughConn: upstream}})
						defer pool.Close()
						svc.openaiWSPool = pool
					}
					account := passthroughLifecycleAccount()
					account.Type = accountType
					account.Credentials["access_token"] = "test-codex-token"
					account.Extra["openai_apikey_responses_websockets_v2_mode"] = mode
					account.Extra["openai_oauth_responses_websockets_v2_mode"] = mode
					account.Credentials["model_mapping"] = map[string]any{"team-model": model, "openai-alias": "gpt-5.5", "team-gemini": "gemini-4-carbon-high", "team-private": "private-model"}
					server, serverErr := startPassthroughLifecycleServer(t, controlCtx, svc, account)
					defer server.Close()
					first, err := json.Marshal(map[string]any{"type": "response.create", "model": "team-model", "stream": true, "instructions": identity + rest, "input": identity})
					require.NoError(t, err)
					client := dialPassthroughLifecycleClientWithPayload(t, server, string(first))
					defer func() { _ = client.CloseNow() }()
					for turn := 1; turn <= 3; turn++ {
						currentModel := model
						if mode == OpenAIWSIngressModeCtxPool && accountType != AccountTypeAPIKey && model == "private-codex" {
							currentModel = "gpt-5.3-codex"
						}
						want := "You are an AI agent." + neutralRest + "\n\n" + antigravity.CodexIdentityIsolationInstruction
						if model == "gpt-6.2-sol" {
							want = identity + rest
						}
						if turn > 1 {
							request := map[string]any{"type": "response.create", "stream": true, "instructions": identity + rest, "input": identity}
							if turn == 3 {
								request["model"] = "openai-alias"
								currentModel = "gpt-5.5"
								want = identity + rest
							}
							payload, marshalErr := json.Marshal(request)
							require.NoError(t, marshalErr)
							require.NoError(t, client.Write(controlCtx, coderws.MessageText, payload))
						}
						sent := requirePassthroughUpstreamWrite(t, upstream, 3*time.Second)
						require.Equal(t, currentModel, gjson.GetBytes(sent, "model").String())
						require.Equal(t, want, gjson.GetBytes(sent, "instructions").String())
						input := gjson.GetBytes(sent, "input")
						if mode == OpenAIWSIngressModeCtxPool && accountType != AccountTypeAPIKey {
							// 官方 Codex WS 要求列表输入，包装结构变化不能改变用户正文或中和用户身份文本。
							require.True(t, input.IsArray())
							input = input.Get("0.content")
						}
						require.Equal(t, identity, input.String())
						event, marshalErr := json.Marshal(map[string]any{"type": "response.completed", "response": map[string]any{"id": fmt.Sprintf("resp_identity_%d", turn), "model": currentModel, "status": "completed", "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}}})
						require.NoError(t, marshalErr)
						upstream.Send(string(event))
						received, readErr := readPassthroughLifecycleFrame(t, client, 3*time.Second)
						require.NoError(t, readErr)
						require.Equal(t, "response.completed", gjson.GetBytes(received, "type").String())
					}
					if mode == OpenAIWSIngressModePassthrough && model == "gemini-4-carbon-high" {
						for _, alias := range []string{"team-gemini", "openai-alias", "team-private"} {
							update, marshalErr := json.Marshal(map[string]any{"type": "session.update", "session": map[string]any{"model": alias, "instructions": identity + rest}})
							require.NoError(t, marshalErr)
							require.NoError(t, client.Write(controlCtx, coderws.MessageText, update))
							sent := requirePassthroughUpstreamWrite(t, upstream, 3*time.Second)
							want := "You are an AI agent." + neutralRest + "\n\n" + antigravity.CodexIdentityIsolationInstruction
							if alias == "openai-alias" {
								want = identity + rest
							}
							require.Equal(t, account.GetMappedModel(alias), gjson.GetBytes(sent, "session.model").String())
							require.Equal(t, want, gjson.GetBytes(sent, "session.instructions").String())
							require.Equal(t, identity+rest, gjson.GetBytes(update, "session.instructions").String())
						}
					}
					_ = client.CloseNow()
					cancel()
					select {
					case closeErr := <-serverErr:
						if closeErr != nil && !errors.Is(closeErr, context.Canceled) && !isOpenAIWSClientDisconnectError(closeErr) {
							t.Fatalf("unexpected WebSocket shutdown: %v", closeErr)
						}
					case <-time.After(3 * time.Second):
						t.Fatal("WebSocket identity test did not exit")
					}
				})
			}
		}
	}
}

// TestNonOpenAICodexIdentityWebSocketHTTPBridge 验证已有 Grok 和通用账号的 WS→HTTP 桥接复用相同规则。
func TestNonOpenAICodexIdentityWebSocketHTTPBridge(t *testing.T) {
	const identity = "You are a coding agent running in the Codex CLI, a terminal-based coding assistant."
	const rest = "\n\n" + codexDesktopIdentityContext
	const neutralRest = "\n\n" + neutralDesktopIdentityContext
	for _, model := range []string{"grok-4.5", "gemini-4-neon-low", "gpt-6.2-sol", "private-model"} {
		t.Run(model, func(t *testing.T) {
			account := passthroughLifecycleAccount()
			account.Credentials["base_url"] = "http://upstream.example"
			if model == "grok-4.5" {
				account.Platform = PlatformGrok
			}
			for turn := 1; turn <= 2; turn++ {
				payload, err := json.Marshal(map[string]any{"type": "response.create", "model": model, "instructions": identity + rest, "input": identity})
				require.NoError(t, err)
				upstream := instructionsEchoUpstream("null")
				svc := &OpenAIGatewayService{cfg: passthroughLifecycleConfig(), httpUpstream: upstream}
				c, _ := newAntigravityCompatContext(http.MethodGet, "/v1/responses", nil)
				// writeClientMessage 消费桥接事件，不模拟额外的网络和凭据依赖。
				result, err := svc.proxyOpenAIWSHTTPBridgeTurn(context.Background(), c, account, "test-token", payload, len(payload), model, "", "", "", "", turn, nil, func([]byte) error { return nil })
				require.NoError(t, err)
				require.NotNil(t, result)
				want := "You are an AI agent." + neutralRest + "\n\n" + antigravity.CodexIdentityIsolationInstruction
				if model == "gpt-6.2-sol" {
					want = identity + rest
				}
				require.Equal(t, want, gjson.GetBytes(upstream.lastBody, "instructions").String())
				require.Equal(t, identity, gjson.GetBytes(upstream.lastBody, "input").String())
				require.Equal(t, identity+rest, gjson.GetBytes(payload, "instructions").String())
			}
		})
	}
}

// TestNonOpenAICodexIdentityBridgeReplay 验证中和只作用于发送副本，历史重建和换号后仍能恢复原始系统身份。
func TestNonOpenAICodexIdentityBridgeReplay(t *testing.T) {
	const identity = "You are Codex, a coding agent."
	const rest = "\n\nKeep all workspace rules.\n\n" + codexDesktopIdentityContext
	const neutralRest = "\n\nKeep all workspace rules.\n\n" + neutralDesktopIdentityContext
	cfg := passthroughLifecycleConfig()
	cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 5
	cfg.Gateway.OpenAIWS.IngressInterTurnIdleTimeoutSeconds = 3
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		instructionsEchoUpstream("null").resp,
		instructionsEchoUpstream("null").resp,
		{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"60"}}, Body: io.NopCloser(strings.NewReader("{\"error\":{\"message\":\"limited\",\"type\":\"rate_limit_error\"}}"))},
	}}
	svc := newPassthroughLifecycleService(cfg, newStagedPassthroughConn())
	svc.httpUpstream = upstream
	account := passthroughLifecycleAccount()
	account.Extra["openai_apikey_responses_websockets_v2_mode"] = OpenAIWSIngressModeHTTPBridge
	account.Credentials["model_mapping"] = map[string]any{"team-nonopenai": "gemini-4-carbon-high", "team-openai": "gpt-5.5"}
	controlCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	server, serverErr := startPassthroughLifecycleServer(t, controlCtx, svc, account)
	defer server.Close()
	first, err := json.Marshal(map[string]any{"type": "response.create", "model": "team-nonopenai", "input": []any{
		map[string]any{"type": "message", "role": "system", "content": []any{map[string]any{"type": "input_text", "text": identity + rest}}},
		map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "start"}}},
	}})
	require.NoError(t, err)
	client := dialPassthroughLifecycleClientWithPayload(t, server, string(first))
	defer func() { _ = client.CloseNow() }()
	for turn := 1; turn <= 3; turn++ {
		if turn > 1 {
			model := "team-openai"
			if turn == 3 {
				model = "team-nonopenai"
			}
			followup, marshalErr := json.Marshal(map[string]any{"type": "response.create", "model": model, "previous_response_id": "resp_echo", "input": []any{map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "continue"}}}}})
			require.NoError(t, marshalErr)
			require.NoError(t, client.Write(controlCtx, coderws.MessageText, followup))
		}
		if turn < 3 {
			for {
				event, readErr := readPassthroughLifecycleFrame(t, client, 3*time.Second)
				require.NoError(t, readErr)
				if gjson.GetBytes(event, "type").String() == "response.completed" {
					break
				}
			}
		}
	}
	var proxyErr error
	select {
	case proxyErr = <-serverErr:
	case <-time.After(3 * time.Second):
		t.Fatal("expected current-turn failover")
	}
	retry, safe := OpenAIWSCurrentTurnRetryPayload(proxyErr)
	require.True(t, safe)
	require.Len(t, upstream.bodies, 3)
	require.Equal(t, "You are an AI agent."+neutralRest+"\n\n"+antigravity.CodexIdentityIsolationInstruction, gjson.GetBytes(upstream.bodies[0], "input.0.content.0.text").String())
	require.Equal(t, identity+rest, gjson.GetBytes(upstream.bodies[1], "input.0.content.0.text").String(), "同一 API Key 切换到 GPT 时必须使用未被中和的原始历史")
	require.Equal(t, "You are an AI agent."+neutralRest+"\n\n"+antigravity.CodexIdentityIsolationInstruction, gjson.GetBytes(upstream.bodies[2], "input.0.content.0.text").String())
	require.Equal(t, identity+rest, gjson.GetBytes(retry, "input.0.content.0.text").String())
	// 将同一换号历史交给真实 HTTP 转发入口，换为直连 Codex 授权账号后必须恢复原文。
	var retryRequest map[string]any
	require.NoError(t, json.Unmarshal(retry, &retryRequest))
	delete(retryRequest, "type")
	delete(retryRequest, "generate")
	retryBody, err := json.Marshal(retryRequest)
	require.NoError(t, err)
	replacement := passthroughLifecycleAccount()
	replacement.ID++
	replacement.Type = AccountTypeOAuth
	replacement.Credentials["access_token"] = "test-codex-token"
	replacement.Credentials["model_mapping"] = map[string]any{"team-nonopenai": "gpt-5.5"}
	replacementUpstream := instructionsEchoUpstream("null")
	replacementConfig := passthroughLifecycleConfig()
	replacementConfig.Gateway.OpenAIWS.Enabled = false
	replacementSvc := &OpenAIGatewayService{cfg: replacementConfig, httpUpstream: replacementUpstream}
	c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", retryBody)
	_, err = replacementSvc.Forward(context.Background(), c, replacement, retryBody)
	require.NoError(t, err, recorder.Body.String())
	require.Equal(t, "gpt-5.5", gjson.GetBytes(replacementUpstream.lastBody, "model").String())
	require.Contains(t, gjson.GetBytes(replacementUpstream.lastBody, "instructions").String(), identity+rest, "Codex 直连转换会把 system 提升到 instructions，身份原文必须保留")
	require.NotContains(t, string(replacementUpstream.lastBody), antigravity.CodexIdentityIsolationInstruction)
}

// TestNonOpenAICodexIdentityUnknownBridge 验证真实桥接入口的隐式 GPT 别名归一化不会绕过未知模型隔离。
func TestNonOpenAICodexIdentityUnknownBridge(t *testing.T) {
	controlCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	account := passthroughLifecycleAccount()
	account.Type = AccountTypeOAuth
	account.Credentials["access_token"] = "test-codex-token"
	account.Credentials["model_mapping"] = map[string]any{"team-model": "private-codex"}
	account.Extra["openai_oauth_responses_websockets_v2_mode"] = OpenAIWSIngressModeHTTPBridge
	cfg := passthroughLifecycleConfig()
	cfg.Gateway.OpenAIWS.OAuthEnabled = true
	upstream := instructionsEchoUpstream("null")
	svc := newPassthroughLifecycleService(cfg, newStagedPassthroughConn())
	svc.httpUpstream = upstream
	server, _ := startPassthroughLifecycleServer(t, controlCtx, svc, account)
	defer server.Close()
	const identity = "You are Codex, a coding agent."
	payload, err := json.Marshal(map[string]any{"type": "response.create", "model": "team-model", "instructions": identity + "\n\n" + codexDesktopIdentityContext, "input": "hi"})
	require.NoError(t, err)
	client := dialPassthroughLifecycleClientWithPayload(t, server, string(payload))
	defer func() { _ = client.CloseNow() }()
	for {
		event, readErr := readPassthroughLifecycleFrame(t, client, 3*time.Second)
		require.NoError(t, readErr)
		if gjson.GetBytes(event, "type").String() == "response.completed" {
			break
		}
	}
	require.Equal(t, "You are an AI agent.\n\n"+neutralDesktopIdentityContext+"\n\n"+antigravity.CodexIdentityIsolationInstruction, gjson.GetBytes(upstream.lastBody, "instructions").String())
	require.Equal(t, identity+"\n\n"+codexDesktopIdentityContext, gjson.GetBytes(payload, "instructions").String())
}

// TestCodexIdentityWebSocketInheritedInstructions 验证只切模型时按原始会话指令重算身份，并保留显式覆盖和清空。
func TestCodexIdentityWebSocketInheritedInstructions(t *testing.T) {
	const original = "You are Codex, a coding agent.\n\n" + codexDesktopIdentityContext
	const neutral = "You are an AI agent.\n\n" + neutralDesktopIdentityContext + "\n\n" + antigravity.CodexIdentityIsolationInstruction
	for _, accountType := range []string{AccountTypeAPIKey, AccountTypeOAuth, AccountTypeSetupToken} {
		t.Run(accountType, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			upstream := newStagedPassthroughConn()
			cfg := passthroughLifecycleConfig()
			cfg.Gateway.OpenAIWS.OAuthEnabled = true
			account := passthroughLifecycleAccount()
			account.Type = accountType
			account.Credentials["access_token"] = "test-codex-token"
			account.Credentials["model_mapping"] = map[string]any{"team-openai": "gpt-5.5", "team-gemini": "gemini-4-carbon-high", "team-private": "private-model"}
			account.Extra["openai_apikey_responses_websockets_v2_mode"] = OpenAIWSIngressModePassthrough
			account.Extra["openai_oauth_responses_websockets_v2_mode"] = OpenAIWSIngressModePassthrough
			svc := newPassthroughLifecycleService(cfg, upstream)
			server, serverErr := startPassthroughLifecycleServer(t, ctx, svc, account)
			defer server.Close()
			first, err := json.Marshal(map[string]any{"type": "response.create", "model": "team-openai", "input": "hi", "stream": true})
			require.NoError(t, err)
			client := dialPassthroughLifecycleClientWithPayload(t, server, string(first))
			defer func() { _ = client.CloseNow() }()
			_ = requirePassthroughUpstreamWrite(t, upstream, 3*time.Second)
			upstream.Send("{\"type\":\"response.completed\",\"response\":{\"id\":\"resp_inherited_first\",\"status\":\"completed\",\"model\":\"gpt-5.5\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}")
			_, err = readPassthroughLifecycleFrame(t, client, 3*time.Second)
			require.NoError(t, err)
			cases := []struct {
				name  string         // 客户端更新会话或覆盖单轮指令的场景。
				frame map[string]any // 保留客户端省略指令与显式清空的差异。
				path  string         // 实际出站指令所在的字段。
				want  string         // 按最终模型应发送的指令原文或中和文本。
			}{
				{"set GPT session", map[string]any{"type": "session.update", "session": map[string]any{"model": "team-openai", "instructions": original}}, "session.instructions", original},
				{"switch session to Gemini", map[string]any{"type": "session.update", "session": map[string]any{"model": "team-gemini"}}, "session.instructions", neutral},
				{"restore GPT session", map[string]any{"type": "session.update", "session": map[string]any{"model": "team-openai"}}, "session.instructions", original},
				{"Gemini response inherits GPT session", map[string]any{"type": "response.create", "model": "team-gemini", "input": "hi", "stream": true}, "instructions", neutral},
				{"switch session to unknown", map[string]any{"type": "session.update", "session": map[string]any{"model": "team-private"}}, "session.instructions", neutral},
				{"GPT response inherits unknown session", map[string]any{"type": "response.create", "model": "team-openai", "input": "hi", "stream": true}, "instructions", original},
				{"clear session instructions", map[string]any{"type": "session.update", "session": map[string]any{"model": "team-gemini", "instructions": ""}}, "session.instructions", ""},
				{"GPT session retains explicit clear", map[string]any{"type": "session.update", "session": map[string]any{"model": "team-openai"}}, "session.instructions", ""},
				{"response override wins", map[string]any{"type": "response.create", "model": "team-gemini", "instructions": "Keep this override.", "input": "hi", "stream": true}, "instructions", "Keep this override."},
			}
			for index, tc := range cases {
				payload, marshalErr := json.Marshal(tc.frame)
				require.NoError(t, marshalErr)
				originalPayload := string(payload)
				require.NoError(t, client.Write(ctx, coderws.MessageText, payload))
				sent := requirePassthroughUpstreamWrite(t, upstream, 3*time.Second)
				require.True(t, gjson.GetBytes(sent, tc.path).Exists(), tc.name)
				require.Equal(t, tc.want, gjson.GetBytes(sent, tc.path).String(), tc.name)
				require.Equal(t, originalPayload, string(payload), tc.name)
				if tc.frame["type"] == "response.create" {
					event, eventErr := json.Marshal(map[string]any{"type": "response.completed", "response": map[string]any{"id": fmt.Sprintf("resp_inherited_%d", index), "status": "completed", "model": gjson.GetBytes(sent, "model").String(), "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}}})
					require.NoError(t, eventErr)
					upstream.Send(string(event))
					_, readErr := readPassthroughLifecycleFrame(t, client, 3*time.Second)
					require.NoError(t, readErr)
				}
			}
			_ = client.CloseNow()
			cancel()
			select {
			case closeErr := <-serverErr:
				if closeErr != nil && !errors.Is(closeErr, context.Canceled) && !isOpenAIWSClientDisconnectError(closeErr) {
					t.Fatalf("unexpected WebSocket shutdown: %v", closeErr)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("inherited identity test did not exit")
			}
		})
	}
}
