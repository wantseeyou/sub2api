package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 通过真实升级连接验证握手公布的字节数、压缩消息首包限制及非 Codex 客户端隔离。
func TestCodexBodyLimitWebSocket(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const mib = 1 << 20
	history := strings.Repeat("x", mib)
	ordinary := `{"type":"response.create","model":"blocked","input":[{"role":"user","content":"` + history + `"}]}`
	compact := `{"type":"response.create","model":"blocked","stream":true,"input":[{"role":"user","content":"` + history + `"},{"type":"compaction_trigger"}]}`
	// 白名单关闭码 1008 表示消息已通过大小检查；1009 表示消息在准入前就被拦截。
	for _, tc := range []struct {
		name     string             // 客户端或配置场景。
		path     string             // 握手使用的 Responses 入口。
		agent    string             // 原始 User-Agent，专用路径允许为空。
		setting  string             // 后台保存的 MiB 数，空字符串模拟旧库。
		explicit int                // 部署方显式指定的 WS 硬上限（MiB），0 表示内置默认值。
		want     int                // 握手公布的单条消息硬上限（MiB）。
		payload  string             // 客户端首条消息，按解压后长度检查。
		status   coderws.StatusCode // 期望客户端实际收到的关闭码。
	}{
		{"default", "/backend-api/codex/responses", "", "", 0, 256, ordinary, coderws.StatusPolicyViolation},
		{"smaller", "/v1/responses", "codex_cli_rs/0.141.0", "1", 0, 256, ordinary, coderws.StatusMessageTooBig},
		{"larger", "/responses", "Codex Desktop/0.178.0", "96", 0, 256, ordinary, coderws.StatusPolicyViolation},
		{"compact", "/v1/responses", "codex_cli_rs/0.141.0", "1", 0, 256, compact, coderws.StatusPolicyViolation},
		{"not response.create", "/v1/responses", "codex_cli_rs/0.141.0", "1", 0, 256, strings.Replace(compact, "response.create", "session.update", 1), coderws.StatusMessageTooBig},
		{"explicit cap", "/responses", "codex-tui/0.141.0", "1", 64, 64, ordinary, coderws.StatusMessageTooBig},
		{"compact over explicit cap", "/backend-api/codex/responses", "", "1", 1, 1, compact, coderws.StatusMessageTooBig},
		{"other client", "/v1/responses", "OpenAI/Python", "1", 0, 64, ordinary, coderws.StatusPolicyViolation},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newOpenAIHandlerForPreviousResponseIDValidation(t, nil)
			h.cfg = &config.Config{}
			h.cfg.Gateway.OpenAIWS.ClientReadLimitBytes = 64 * mib
			h.cfg.Gateway.OpenAIWS.ClientReadLimitBytesDefaulted = tc.explicit == 0
			if tc.explicit > 0 {
				h.cfg.Gateway.OpenAIWS.ClientReadLimitBytes = int64(tc.explicit * mib)
			}
			settings := service.NewSettingService(&contentModerationHandlerSettingRepo{
				values: map[string]string{service.SettingKeyCodexMaxBodySizeMiB: tc.setting},
			}, h.cfg)
			router := gin.New()
			router.GET(tc.path, func(c *gin.Context) {
				c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 101, User: &service.User{ID: 1}, Group: wsAllowlistGroup(true, "allowed")})
				c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 1, Concurrency: 1})
			}, middleware.CodexRequestBodyLimit(settings, 2*mib), h.ResponsesWebSocket)
			server := httptest.NewServer(router)
			defer server.Close()

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			conn, resp, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+tc.path, &coderws.DialOptions{
				HTTPHeader:      http.Header{"User-Agent": []string{tc.agent}},
				CompressionMode: coderws.CompressionContextTakeover,
			})
			require.NoError(t, err)
			defer func() { _ = conn.CloseNow() }()
			require.Equal(t, strconv.Itoa(tc.want*mib), resp.Header.Get("x-codex-websocket-max-message-bytes"))
			require.NoError(t, conn.Write(ctx, coderws.MessageText, []byte(tc.payload)))
			_, _, err = conn.Read(ctx)
			require.Equal(t, tc.status, coderws.CloseStatus(err), "%v", err)
			if tc.status == coderws.StatusPolicyViolation {
				require.ErrorContains(t, err, "not available for this group")
			}
		})
	}
}

// V2 可出现在首条或后续消息；豁免不得延续到同一连接的下一条普通请求。
func TestCodexBodyLimitWebSocketCompactionV2(t *testing.T) {
	const chat = `{"type":"response.create","model":"gpt-5.4","input":[]}`
	const compact = `{"type":"response.create","model":"gpt-5.4","input":[{"type":"compaction_trigger"}]}`
	const text = `{"type":"response.create","model":"gpt-5.4","input":[{"role":"user","content":"compaction_trigger"}]}`
	limit := func(c *gin.Context) {
		c.Request = c.Request.WithContext(httputil.WithRequestBodyLimit(c.Request.Context(), int64(len(chat))))
		c.Next()
	}
	for _, mode := range []string{service.OpenAIWSIngressModePassthrough, service.OpenAIWSIngressModeCtxPool} {
		t.Run(mode, func(t *testing.T) {
			got := runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
				ingressMode:       mode,
				archiveMiddleware: limit,
				firstPayload:      compact,
				midPayload:        chat,
				secondPayload:     compact,
			})
			require.Len(t, got.logs, 3)
			require.True(t, got.logs[0].NativeCompactionV2)
			require.False(t, got.logs[1].NativeCompactionV2)
			require.True(t, got.logs[2].NativeCompactionV2)

			runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
				ingressMode:             mode,
				archiveMiddleware:       limit,
				firstPayload:            compact,
				secondPayload:           text,
				secondTurnCloseExpected: true,
				closeStatus:             coderws.StatusMessageTooBig,
				closeReason:             "read limited",
			})
		})
	}
}

// 首轮正好等于上限时应转发，第二轮多一个字节即关闭连接，不能继续发送到上游。
func TestCodexBodyLimitWebSocketSubsequentMessage(t *testing.T) {
	const first = `{"type":"response.create","model":"gpt-5.4","stream":false}`
	runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
		archiveMiddleware: func(c *gin.Context) {
			c.Request = c.Request.WithContext(httputil.WithRequestBodyLimit(c.Request.Context(), int64(len(first))))
			c.Next()
		},
		firstPayload:            first,
		secondPayload:           first + " ",
		secondTurnCloseExpected: true,
		closeStatus:             coderws.StatusMessageTooBig,
		closeReason:             "read limited",
	})
}
