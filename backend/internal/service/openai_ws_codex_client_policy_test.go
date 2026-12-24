package service

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// TestPassthroughIngressCodexRawFingerprint 验证 OAuth 收敛不能补齐缺失入站指纹，同时保持出站回调的既有正文契约。
func TestPassthroughIngressCodexRawFingerprint(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const allowed = `{"type":"response.create","model":"gpt-5.1","client_metadata":{"x-codex-installation-id":"client-installation"}}`
	const missing = `{"type":"response.create","model":"gpt-5.1"}`
	for _, mode := range []string{"device", "session", "full"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(context.Canceled)
			ctx = WithGroupCodexBodyFingerprint(ctx, []openai.EngineFingerprintSignal{{Type: openai.FingerprintSignalBodyPath, Match: []string{"client_metadata.x-codex-installation-id"}, Required: true}})
			upstream := newStagedPassthroughConn()
			upstream.Send(`{"type":"response.completed","response":{"id":"resp_raw_1","model":"gpt-5.1"}}`)
			account := newTestOAuthAccount(901, map[string]any{
				"codex_fingerprint_mode":                    mode,
				"openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModePassthrough,
			})
			account.Concurrency = 1
			cfg := passthroughLifecycleConfig()
			cfg.Gateway.OpenAIWS.OAuthEnabled = true
			checkedTurns := make(chan int, 2)
			outboundPayloads := make(chan []byte, 2)
			hooks := &OpenAIWSIngressHooks{
				BeforeClientRequest: func(turn int, raw []byte) error {
					checkedTurns <- turn
					if !GroupCodexBodyFingerprintAllowed(ctx, raw) {
						return NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "missing body fingerprint", nil)
					}
					return nil
				},
				BeforeRequest: func(_ int, payload []byte, _ string) error {
					outboundPayloads <- payload
					return nil
				},
			}
			server, serverErr := startPassthroughHookRecordingServer(t, ctx, newPassthroughLifecycleService(cfg, upstream), account, hooks)
			defer server.Close()
			client := dialPassthroughLifecycleClientWithPayload(t, server, allowed)
			defer func() { _ = client.CloseNow() }()
			first := requirePassthroughUpstreamWrite(t, upstream, time.Second)
			require.NotEmpty(t, gjson.GetBytes(first, "client_metadata.x-codex-installation-id").String())
			require.NotEqual(t, "client-installation", gjson.GetBytes(first, "client_metadata.x-codex-installation-id").String())
			_, err := readPassthroughLifecycleFrame(t, client, 3*time.Second)
			require.NoError(t, err)

			writeCtx, cancelWrite := context.WithTimeout(ctx, time.Second)
			err = client.Write(writeCtx, coderws.MessageText, []byte(allowed))
			cancelWrite()
			require.NoError(t, err)
			requirePassthroughUpstreamWrite(t, upstream, time.Second)
			upstream.Send(`{"type":"response.completed","response":{"id":"resp_raw_2","model":"gpt-5.1"}}`)
			_, err = readPassthroughLifecycleFrame(t, client, 3*time.Second)
			require.NoError(t, err)
			outbound := <-outboundPayloads
			require.NotEmpty(t, gjson.GetBytes(outbound, "client_metadata.x-codex-installation-id").String())
			require.NotEqual(t, "client-installation", gjson.GetBytes(outbound, "client_metadata.x-codex-installation-id").String(), "既有 BeforeRequest 仍接收 OAuth 收敛后的正文")

			writeCtx, cancelWrite = context.WithTimeout(ctx, time.Second)
			err = client.Write(writeCtx, coderws.MessageText, []byte(missing))
			cancelWrite()
			require.NoError(t, err)
			// 客户端读取 close 才会应答关闭握手，服务端随后才能返回准入错误。
			_, err = readPassthroughLifecycleFrame(t, client, 3*time.Second)
			require.Equal(t, coderws.StatusPolicyViolation, coderws.CloseStatus(err))
			select {
			case err := <-serverErr:
				var closeErr *OpenAIWSClientCloseError
				require.ErrorAs(t, err, &closeErr)
				require.Equal(t, coderws.StatusPolicyViolation, closeErr.StatusCode())
				require.Contains(t, closeErr.Reason(), "body fingerprint")
			case <-time.After(3 * time.Second):
				t.Fatal("缺失原始指纹的消息未被拒绝")
			}
			require.Equal(t, 2, <-checkedTurns)
			require.Equal(t, 3, <-checkedTurns)
			require.Empty(t, upstream.writes, "缺失原始指纹的消息不得发送到上游")
			require.Empty(t, outboundPayloads, "拒绝发生在出站回调之前")
		})
	}
}
