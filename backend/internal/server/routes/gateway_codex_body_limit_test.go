package routes

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 超过部署硬上限无需读体；仅超过后台上限时还要识别正文里的 V2 压缩信号。
func TestCodexBodyLimitHTTPPreflight(t *testing.T) {
	for _, httpMax := range []int64{256 << 20, 1024} {
		router := gin.New()
		router.POST("/v1/responses", middleware.CodexRequestBodyLimit(nil, httpMax), func(c *gin.Context) {
			t.Fatal("oversized request reached the handler")
		})
		body := strings.NewReader("unread")
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", body)
		req.Header.Set("User-Agent", "codex_cli_rs/0.141.0")
		req.ContentLength = httpMax + 1
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		require.Equal(t, len("unread"), body.Len())
	}
}

// 用白名单拒绝作为已通过大小检查的标志，验证各入口先应用 Codex 上限再进入业务检查。
func TestGatewayRoutesCodexBodyLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	cfg := &config.Config{Gateway: config.GatewayConfig{MaxBodySize: 2 << 20, TextMaxBodySize: 2 << 20}}
	settings := service.NewSettingService(&channelMonitorRouteSettingRepoStub{
		values: map[string]string{service.SettingKeyCodexMaxBodySizeMiB: "1"},
	}, cfg)
	RegisterGatewayRoutes(router,
		&handler.Handlers{Gateway: &handler.GatewayHandler{}, OpenAIGateway: &handler.OpenAIGatewayHandler{}, AsyncImage: handler.NewAsyncImageHandler(nil, nil)},
		middleware.APIKeyAuthMiddleware(func(c *gin.Context) {
			groupID := int64(1)
			c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{
				GroupID: &groupID, Group: allowlistGroup(service.PlatformOpenAI, true, "allowed"),
			})
			c.Next()
		}), nil, nil, nil, settings, nil, cfg)

	const ua = "codex_cli_rs/0.141.0"
	const payload = `{"model":"blocked","input":"x"}`
	boundary := payload + strings.Repeat(" ", (1<<20)-len(payload))
	oversize := boundary + " "
	history := strings.Repeat("x", 1<<20)
	v2 := `{"model":"blocked","stream":true,"input":[{"role":"user","content":"` + history + `"},{"type":"compaction_trigger"}]}`
	v2OverHardLimit := v2 + strings.Repeat(" ", 1<<20)
	ordinary := `{"model":"blocked","stream":true,"input":[{"role":"user","content":"` + history + ` compaction_trigger"}]}`
	// 同一份 JSON 通过不同路由和传输方式进入，区分入口限额与白名单拒绝。
	for _, tc := range []struct {
		path       string // 注册的网关入口。
		agent      string // 未改写的 User-Agent。
		originator string // 仅靠 Originator 识别客户端的场景。
		body       string // 压缩前的完整 JSON。
		chunked    bool   // 是否省略 Content-Length 并分块传输。
		compressed bool   // 是否以 gzip 传送。
		want       int    // 413 表示超限，404 表示已进入白名单检查。
	}{
		{"/v1/responses", ua, "", boundary, false, false, 404},
		{"/v1/responses", ua, "", oversize, false, false, 413},
		{"/responses", "", "codex-tui", oversize, true, false, 413},
		{"/backend-api/codex/responses", "", "", oversize, false, false, 413},
		{"/v1/responses", "Codex Desktop/0.178.0", "", oversize, false, true, 413},
		{"/responses", ua, "", boundary, true, true, 404},
		{"/v1/responses", ua, "", v2, false, false, 404},
		{"/responses", "", "codex-tui", v2, true, false, 404},
		{"/backend-api/codex/responses", "", "", v2, true, true, 404},
		{"/v1/responses", ua, "", strings.Replace(v2, "compaction_trigger", `compaction_\u0074rigger`, 1), false, true, 404},
		{"/v1/responses", ua, "", ordinary, false, false, 413},
		{"/responses", ua, "", strings.Replace(v2, `"input"`, `"metadata"`, 1), true, true, 413},
		{"/responses", ua, "", strings.Replace(v2, `"stream":true`, `"stream":false`, 1), false, false, 413},
		{"/responses", ua, "", strings.Replace(v2, `"stream":true`, `"stream":true,"stream":false`, 1), false, false, 413},
		{"/responses", ua, "", v2 + "invalid", false, false, 413},
		{"/v1/responses", ua, "", v2OverHardLimit, true, true, 413},
		{"/v1/responses", ua, "", v2OverHardLimit, false, false, 413},
		{"/v1/responses/compact", "Codex Desktop/0.178.0", "", oversize, false, true, 404},
		{"/responses/compact", ua, "", oversize, false, false, 404},
		{"/backend-api/codex/responses/compact", "", "", oversize, true, false, 404},
		{"/responses/compact/", "", "codex-tui", oversize, true, true, 404},
		{"/v1/responses/compact", ua, "", oversize + oversize, true, true, 413},
		{"/backend-api/codex/responses/compact", "", "", oversize + oversize, true, false, 413},
		{"/v1/responses", "other/codex_cli_rs/1", "", oversize, false, false, 404},
		{"/responses", "OpenAI/Python", "", oversize, true, true, 404},
		{"/v1/responses/input_tokens", ua, "", oversize, false, false, 404},
		{"/v1/chat/completions", ua, "", oversize, false, false, 404},
		{"/v1/messages", ua, "", oversize, false, false, 404},
		{"/v1/images/generations", ua, "", oversize, false, false, 404},
		{"/v1/responses", ua, "", oversize + oversize, true, false, 413},
	} {
		t.Run(tc.path, func(t *testing.T) {
			body := []byte(tc.body)
			if tc.compressed {
				var buf bytes.Buffer
				w := gzip.NewWriter(&buf)
				_, err := w.Write(body)
				require.NoError(t, err)
				require.NoError(t, w.Close())
				body = buf.Bytes()
			}
			req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(body))
			req.Header.Set("User-Agent", tc.agent)
			req.Header.Set("Originator", tc.originator)
			req.Header.Set("Content-Type", "application/json")
			if tc.compressed {
				req.Header.Set("Content-Encoding", "gzip")
			}
			if tc.chunked {
				req.ContentLength = -1
				req.TransferEncoding = []string{"chunked"}
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			require.Equal(t, tc.want, rec.Code, rec.Body.String())
			if tc.want == 413 {
				// 超出 2 MiB 网关硬上限时，读体或解压会在识别压缩请求前终止。
				if len(tc.body) > 2<<20 {
					require.Contains(t, rec.Body.String(), "limit is 2MB")
				} else {
					require.Contains(t, rec.Body.String(), "limit is 1MB")
				}
			} else {
				require.Contains(t, rec.Body.String(), "not available for this group")
			}
		})
	}

	// 不压缩的数据加上 gzip 封装超过了上限；不能只检查解码后的 JSON 长度。
	t.Run("chunked gzip wire limit", func(t *testing.T) {
		var buf bytes.Buffer
		w, err := gzip.NewWriterLevel(&buf, gzip.NoCompression)
		require.NoError(t, err)
		_, err = w.Write([]byte(boundary))
		require.NoError(t, err)
		require.NoError(t, w.Close())
		require.Greater(t, buf.Len(), 1<<20)
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", &buf)
		req.ContentLength = -1
		req.TransferEncoding = []string{"chunked"}
		req.Header.Set("User-Agent", ua)
		req.Header.Set("Content-Encoding", "gzip")
		req.Header.Set("x-codex-beta-features", "remote_compaction_v2")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		require.Contains(t, rec.Body.String(), "limit is 1MB")
	})
}
