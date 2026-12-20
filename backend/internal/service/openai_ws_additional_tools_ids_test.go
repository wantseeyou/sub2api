package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const (
	testCodexAdditionalToolsUUIDID    = "at_01a27eae-8199-71c3-b9ca-174bb9204d26"
	testCodexAdditionalToolsCompactID = "at_01a27eae819971c3b9ca174bb9204d26"
)

// OAuth WebSocket frames keep Codex's hyphenated additional_tools ids (and the
// matching item_reference ids); the HTTP compatibility path still compacts them.
func TestOpenAIWSCompatibilityKeepsAdditionalToolsIDs(t *testing.T) {
	body := []byte(`{"type":"response.create","model":"gpt-5.5","previous_response_id":"resp_prewarm","input":[` +
		`{"type":"additional_tools","id":"` + testCodexAdditionalToolsUUIDID + `","role":"developer","tools":[{"type":"namespace","name":"functions","description":"","tools":[{"type":"custom","name":"exec","description":"run"}]}]},` +
		`{"type":"item_reference","id":"` + testCodexAdditionalToolsUUIDID + `"},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}

	for _, normalize := range []struct {
		name string
		fn   func([]byte) ([]byte, bool, error)
	}{
		{"with_config", func(b []byte) ([]byte, bool, error) {
			return normalizeOpenAIResponsesWebSocketCompatibilityBodyWithConfig(nil, b, account, true)
		}},
		{"without_config", func(b []byte) ([]byte, bool, error) {
			return normalizeOpenAIResponsesWebSocketCompatibilityBody(b, account, true)
		}},
	} {
		t.Run("ws_"+normalize.name, func(t *testing.T) {
			out, _, err := normalize.fn(body)
			require.NoError(t, err)
			require.Equal(t, testCodexAdditionalToolsUUIDID, gjson.GetBytes(out, "input.0.id").String())
			require.Equal(t, testCodexAdditionalToolsUUIDID, gjson.GetBytes(out, "input.1.id").String())
		})
	}

	t.Run("apikey_ws_and_http_unchanged", func(t *testing.T) {
		apiKeyAccount := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
		for _, opts := range []openAIResponsesCompatibilityOptions{{WebSocket: true, ResponsesLite: true}, {}} {
			out, _, err := normalizeOpenAIResponsesCompatibilityBodyWithOptions(body, apiKeyAccount, opts)
			require.NoError(t, err)
			require.Equal(t, testCodexAdditionalToolsUUIDID, gjson.GetBytes(out, "input.0.id").String())
			require.Equal(t, testCodexAdditionalToolsUUIDID, gjson.GetBytes(out, "input.1.id").String())
		}
	})

	t.Run("http_still_compacts", func(t *testing.T) {
		out, changed, err := normalizeOpenAIResponsesCompatibilityBodyWithOptions(body, account, openAIResponsesCompatibilityOptions{})
		require.NoError(t, err)
		require.True(t, changed)
		require.Equal(t, testCodexAdditionalToolsCompactID, gjson.GetBytes(out, "input.0.id").String())
		require.Equal(t, testCodexAdditionalToolsCompactID, gjson.GetBytes(out, "input.1.id").String())
	})
}

// TestOpenAIHTTPToWSAdditionalToolsIDs 验证转发和透传均按最终出站协议处理声明及引用的 ID。
func TestOpenAIHTTPToWSAdditionalToolsIDs(t *testing.T) {
	body := []byte(`{"model":"gpt-5.4","instructions":"test","input":[` +
		`{"type":"additional_tools","id":"` + testCodexAdditionalToolsUUIDID + `","role":"developer","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]},` +
		`{"type":"item_reference","id":"` + testCodexAdditionalToolsUUIDID + `"},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
	for _, tc := range []struct {
		name        string // 转发方式与实际出站协议。
		passthrough bool   // 是否使用透传账号。
		oversized   bool   // 是否触发超限回退到 HTTP。
	}{
		{"ws", false, false},
		{"passthrough_ws", true, false},
		{"oversized_http", false, true},
		{"passthrough_oversized_http", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{}
			ws := &cfg.Gateway.OpenAIWS
			ws.Enabled, ws.OAuthEnabled, ws.ResponsesWebsocketsV2 = true, true, true
			ws.MaxConnsPerAccount, ws.MaxIdlePerAccount = 1, 1
			ws.HTTPBridgeEnabled = true
			if tc.oversized {
				ws.HTTPBridgeThresholdBytes = int64(len(body))
			}
			conn := &openAIWSCaptureConn{events: [][]byte{
				[]byte(`{"type":"response.completed","response":{"id":"resp_ids","model":"gpt-5.4","status":"completed","usage":{"input_tokens":1,"output_tokens":1}}}`),
			}}
			pool := newOpenAIWSConnPool(cfg)
			pool.setClientDialerForTest(&openAIWSCaptureDialer{conn: conn})
			t.Cleanup(pool.Close)
			upstream := instructionsEchoUpstream("null")
			svc := &OpenAIGatewayService{
				cfg: cfg, httpUpstream: upstream, cache: &stubGatewayCache{},
				openaiWSResolver: NewOpenAIWSProtocolResolver(cfg), openaiWSPool: pool,
				toolCorrector: NewCodexToolCorrector(),
			}
			account := &Account{
				ID: 101, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 1,
				Credentials: map[string]any{"access_token": "test-token", "chatgpt_account_id": "acct-test"},
				Extra: map[string]any{
					"openai_passthrough": tc.passthrough, "openai_http_to_ws_enabled": true,
					"responses_websockets_v2_enabled": true,
				},
			}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
			result, err := svc.Forward(c.Request.Context(), c, account, body)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, !tc.oversized, result.OpenAIWSMode)
			var sent, want string
			if tc.oversized {
				require.Nil(t, conn.lastWrite)
				sent, want = string(upstream.lastBody), testCodexAdditionalToolsCompactID
			} else {
				require.Empty(t, upstream.lastBody)
				sent, want = requestToJSONString(conn.lastWrite), testCodexAdditionalToolsUUIDID
			}
			require.Equal(t, want, gjson.Get(sent, `input.#(type=="additional_tools").id`).String())
			require.Equal(t, want, gjson.Get(sent, `input.#(type=="item_reference").id`).String())
		})
	}
}

// A WebSocket frame bridged to HTTP gets the HTTP compaction of
// additional_tools ids again for OAuth accounts; API-key accounts are untouched.
func TestOpenAIWSHTTPBridgeCompactsAdditionalToolsIDsForOAuth(t *testing.T) {
	gin.SetMode(gin.TestMode)
	payload := []byte(`{"type":"response.create","model":"gpt-5.5","stream":true,"input":[` +
		`{"type":"additional_tools","id":"` + testCodexAdditionalToolsUUIDID + `","role":"developer","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]},` +
		`{"type":"item_reference","id":"` + testCodexAdditionalToolsUUIDID + `"},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)

	for _, tc := range []struct {
		name    string
		account *Account
	}{
		{"oauth", &Account{ID: 101, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 1, Credentials: map[string]any{"access_token": "test-token", "chatgpt_account_id": "acct-test"}}},
		{"apikey", &Account{ID: 102, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Concurrency: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sse := strings.Join([]string{
				`data: {"type":"response.completed","response":{"id":"resp_ids","model":"gpt-5.5","status":"completed","usage":{"input_tokens":1,"output_tokens":1}}}`,
				``,
			}, "\n")
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sse)),
			}}
			svc := &OpenAIGatewayService{
				cfg:          &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}},
				httpUpstream: upstream,
			}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)

			_, err := svc.proxyOpenAIWSHTTPBridgeTurn(
				context.Background(), c, tc.account, "test-token", payload, len(payload),
				"gpt-5.5", "", "", "", "", 1,
				nil,
				func([]byte) error { return nil },
			)
			require.NoError(t, err)
			require.NotEmpty(t, upstream.lastBody)
			if tc.account.Type == AccountTypeOAuth {
				require.Equal(t, testCodexAdditionalToolsCompactID, gjson.GetBytes(upstream.lastBody, `input.#(type=="additional_tools").id`).String())
				require.Equal(t, testCodexAdditionalToolsCompactID, gjson.GetBytes(upstream.lastBody, `input.#(type=="item_reference").id`).String())
			} else {
				require.NotContains(t, string(upstream.lastBody), testCodexAdditionalToolsCompactID)
			}
		})
	}
}
