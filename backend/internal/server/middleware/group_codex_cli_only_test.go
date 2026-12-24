//go:build unit

package middleware

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// writableCodexDefaultsRepo 仅为统一规则的中间件集成测试补充写入能力，不改变既有只读夹具。
type writableCodexDefaultsRepo struct {
	fakeSettingRepo // 复用设置读取和缺省行为。
}

// Set 保存模拟统一规则，让后续入口请求读取最新缓存快照。
func (r writableCodexDefaultsRepo) Set(_ context.Context, key, value string) error {
	r.values[key] = value
	return nil
}

// TestGroupCodexCLIOnly 验证分组准入、元数据兼容及无请求体读取的 HTTP/WS 行为。
func TestGroupCodexCLIOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name    string         // 验证场景
		group   *service.Group // 当前 Key 的分组策略
		method  string         // HTTP 方法
		path    string         // 网关入口
		ua      string         // 入站客户端身份
		want    int            // 预期 HTTP 状态
		upgrade bool           // 是否模拟 WebSocket 升级
	}{
		{"无分组保持原行为", nil, "POST", "/v1/responses", "curl/8", 204, false},
		{"关闭限制", &service.Group{}, "POST", "/v1/responses", "curl/8", 204, false},
		{"CLI", &service.Group{CodexCLIOnly: true}, "POST", "/v1/responses", "codex_cli_rs/0.146.1", 204, false},
		{"桌面版", &service.Group{CodexCLIOnly: true}, "POST", "/v1/responses", "Codex Desktop/0.146.1", 204, false},
		{"拒绝第三方", &service.Group{CodexCLIOnly: true}, "POST", "/v1/responses", "curl/8", 403, false},
		{"拒绝空身份", &service.Group{CodexCLIOnly: true}, "POST", "/v1/responses", "", 403, false},
		{"拒绝SDK", &service.Group{CodexCLIOnly: true}, "POST", "/v1/chat/completions", "codex_sdk_ts/0.146.1", 403, false},
		{"拒绝扩展", &service.Group{CodexCLIOnly: true}, "POST", "/v1/responses", "codex_vscode/0.146.1", 403, false},
		{"模型目录同样限制", &service.Group{CodexCLIOnly: true}, "GET", "/v1/models", "curl/8", 403, false},
		{"CLI模型目录", &service.Group{CodexCLIOnly: true}, "GET", "/v1/models", "codex_cli_rs/0.146.1", 204, false},
		{"WS升级前拒绝", &service.Group{CodexCLIOnly: true}, "GET", "/v1/responses", "curl/8", 403, true},
		{"WS桌面版", &service.Group{CodexCLIOnly: true}, "GET", "/v1/responses", "Codex Desktop/0.146.1", 204, true},
		{"Messages协议", &service.Group{CodexCLIOnly: true}, "POST", "/v1/messages", "curl/8", 403, false},
		{"Gemini协议", &service.Group{CodexCLIOnly: true}, "POST", "/v1beta/models/gemini:generateContent", "curl/8", 403, false},
		{"用量自省保持可用", &service.Group{CodexCLIOnly: true}, "GET", "/v1/usage", "curl/8", 204, false},
		{"用量自省别名保持可用", &service.Group{CodexCLIOnly: true}, "GET", "/antigravity/v1/usage", "curl/8", 204, false},
		{"倍率自省保持可用", &service.Group{CodexCLIOnly: true}, "GET", "/v1/sub2api/billing", "curl/8", 204, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var called bool
			var rejection IngressRejectReason
			router := gin.New()
			router.Use(func(c *gin.Context) {
				c.Set(string(ContextKeyAPIKey), &service.APIKey{Group: tt.group})
				c.Next()
				rejection, _ = GetIngressRejectReason(c)
			})
			router.Use(GroupCodexCLIOnly(nil))
			router.Handle(tt.method, tt.path, func(c *gin.Context) {
				called = true
				c.Status(http.StatusNoContent)
			})
			request := httptest.NewRequest(tt.method, tt.path, iotest.ErrReader(errors.New("准入不得读取请求体")))
			request.Header.Set("User-Agent", tt.ua)
			request.Header.Set("x-codex-window-id", "test-window")
			if tt.upgrade {
				request.Header.Set("Connection", "Upgrade")
				request.Header.Set("Upgrade", "websocket")
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, request)
			require.Equal(t, tt.want, w.Code, w.Body.String())
			require.Equal(t, tt.want == 204, called)
			if tt.want == 403 {
				require.Equal(t, IngressRejectCodexClientNotAllowed, rejection)
				require.Contains(t, w.Body.String(), "This group only allows Codex CLI and Codex Desktop")
				if tt.path == "/v1/responses" {
					require.Contains(t, w.Body.String(), `"code":"`)
				}
			}
		})
	}
}

// TestGroupCodexPolicyMiddleware 验证统一版本/指纹规则、app-server 显式权限、预读回填和正文上限。
func TestGroupCodexPolicyMiddleware(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const fingerprintBody = `[{"type":"body_path","match":["client_metadata.x-codex-window-id"],"required":true}]`
	tests := []struct {
		name        string                         // 业务场景。
		policy      service.GroupCodexClientPolicy // 分组版本与客户端权限。
		ua          string                         // 原始 UA。
		originator  string                         // 原始来源。
		version     string                         // 桌面 App 版本头。
		fingerprint bool                           // 是否携带默认引擎头。
		bodyRules   string                         // 自定义正文指纹配置。
		body        string                         // 原始 JSON 正文。
		limit       int64                          // 非零时模拟路由已设置的请求体上限。
		want        int                            // HTTP 结果。
		code        string                         // 拒绝原因。
	}{
		{name: "CLI低版本", policy: service.GroupCodexClientPolicy{MinCLIVersion: "0.178.0"}, ua: "codex-tui/0.177.0", fingerprint: true, want: 403, code: "client_version_too_low"},
		{name: "桌面独立App版本", policy: service.GroupCodexClientPolicy{MinDesktopVersion: "26.1223.1"}, ua: "Codex Desktop/0.170.0 (Windows 11; x86_64)", version: "26.1223.1", fingerprint: true, want: 204},
		{name: "默认拒绝无指纹", ua: "codex-tui/0.180.0", want: 403, code: "missing_engine_fingerprint"},
		{name: "appserver关闭", ua: "Claude Code/0.180.0 (Linux; x86_64)", originator: "Claude Code", fingerprint: true, want: 403, code: "app_server_not_allowed"},
		{name: "appserver开启并校验内核", policy: service.GroupCodexClientPolicy{AllowAppServerClients: true, MinCLIVersion: "0.178.0"}, ua: "Claude Code/0.180.0 (Linux; x86_64)", originator: "Claude Code", fingerprint: true, want: 204},
		{name: "appserver开启也不能缺指纹", policy: service.GroupCodexClientPolicy{AllowAppServerClients: true}, ua: "Claude Code/0.180.0 (Linux; x86_64)", originator: "Claude Code", want: 403, code: "missing_engine_fingerprint"},
		{name: "body指纹通过且正文回填", ua: "codex-tui/0.180.0", bodyRules: fingerprintBody, body: `{"model":"gpt-5.4","client_metadata":{"x-codex-window-id":"test"}}`, want: 204},
		{name: "body指纹缺失", ua: "codex-tui/0.180.0", bodyRules: fingerprintBody, body: `{"model":"gpt-5.4"}`, want: 403, code: "missing_engine_fingerprint"},
		{name: "body指纹尊重大小上限", ua: "codex-tui/0.180.0", bodyRules: fingerprintBody, body: `{"model":"gpt-5.4"}`, limit: 8, want: 413},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			settings := service.NewSettingService(fakeSettingRepo{values: map[string]string{service.SettingKeyCodexCLIOnlyEngineFingerprintSignals: tt.bodyRules}}, &config.Config{})
			router := gin.New()
			router.Use(func(c *gin.Context) {
				c.Set(string(ContextKeyAPIKey), &service.APIKey{Group: &service.Group{CodexCLIOnly: true, CodexClientPolicy: tt.policy}})
				c.Next()
			})
			router.Use(GroupCodexCLIOnly(settings))
			router.POST("/v1/responses", func(c *gin.Context) {
				body, err := io.ReadAll(c.Request.Body)
				require.NoError(t, err)
				require.Equal(t, tt.body, string(body), "指纹预读不能改变下游正文")
				require.True(t, service.HasVerifiedGroupCodexAdmission(c.Request.Context()))
				c.Status(http.StatusNoContent)
			})
			request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(tt.body))
			request.Header.Set("User-Agent", tt.ua)
			request.Header.Set("originator", tt.originator)
			request.Header.Set("version", tt.version)
			request.Header.Set("Content-Type", "application/json")
			if tt.fingerprint {
				request.Header.Set("x-codex-window-id", "test")
			}
			w := httptest.NewRecorder()
			if tt.limit > 0 {
				request.Body = http.MaxBytesReader(w, request.Body, tt.limit)
			}
			router.ServeHTTP(w, request)
			require.Equal(t, tt.want, w.Code, w.Body.String())
			if tt.code != "" {
				var result struct {
					Error struct {
						Code string `json:"code"` // 供客户端判断的拒绝原因。
					} `json:"error"` // 协议错误对象。
				}
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
				require.Equal(t, tt.code, result.Error.Code)
			}
		})
	}
}

// TestGroupCodexFingerprintEndpoints 验证新增推理入口默认要求指纹，资源管理与估算不误拦。
func TestGroupCodexFingerprintEndpoints(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tt := range []struct {
		method string // 网关方法。
		path   string // 原始路由路径。
		want   int    // 没有引擎指纹时的准入结果。
	}{
		{"POST", "/v1beta/interactions", 403},
		{"POST", "/v1/images/generations", 403},
		{"POST", "/v1/images/edits", 403},
		{"POST", "/v1/embeddings", 403},
		{"POST", "/v1/systemone", 403},
		{"POST", "/v1/images/batches", 403},
		{"POST", "/v1/videos", 403},
		{"POST", "/api/v3/contents/generations/tasks", 403},
		{"POST", "/v1/tts", 403},
		{"POST", "/v1/live", 403},
		{"POST", "/backend-api/codex/realtime/calls", 403},
		{"POST", "/v1beta/models/gemini:streamGenerateContent", 403},
		{"POST", "/v1/files", 204},
		{"POST", "/files", 204},
		{"POST", "/v1/custom-voices", 204},
		{"POST", "/v1beta/cachedContents", 204},
		{"POST", "/antigravity/v1/messages/count_tokens", 204},
		{"POST", "/backend-api/codex/responses/input_tokens", 204},
		{"POST", "/v1beta/models/gemini:countTokens", 204},
		{"POST", "/v1/images/batches/42/cancel", 204},
		{"GET", "/v1/models", 204},
		{"GET", "/v1/images/tasks/42", 204},
		{"GET", "/v1beta/interactions/42", 204},
	} {
		t.Run(tt.method+tt.path, func(t *testing.T) {
			router := gin.New()
			router.Use(func(c *gin.Context) {
				c.Set(string(ContextKeyAPIKey), &service.APIKey{Group: &service.Group{CodexCLIOnly: true}})
				c.Next()
			})
			router.Use(GroupCodexCLIOnly(nil))
			router.Handle(tt.method, tt.path, func(c *gin.Context) { c.Status(http.StatusNoContent) })
			request := httptest.NewRequest(tt.method, tt.path, iotest.ErrReader(errors.New("非推理入口不得预读正文")))
			request.Header.Set("User-Agent", "codex_cli_rs/0.180.0 (Future OS; 1.0.0)")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, request)
			require.Equal(t, tt.want, w.Code, w.Body.String())
		})
	}
}

// TestGroupCodexDefaultInheritance 验证同一鉴权快照随默认更新生效，关闭限制与独立覆盖保持不变。
func TestGroupCodexDefaultInheritance(t *testing.T) {
	gin.SetMode(gin.TestMode)
	settings := service.NewSettingService(writableCodexDefaultsRepo{fakeSettingRepo{values: map[string]string{}}}, &config.Config{})
	_, err := settings.SetCodexClientDefaults(t.Context(), service.CodexClientDefaults{MinCLIVersion: "0.178.0"})
	require.NoError(t, err)
	group := &service.Group{CodexCLIOnly: true}
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set(string(ContextKeyAPIKey), &service.APIKey{Group: group}); c.Next() })
	router.Use(GroupCodexCLIOnly(settings))
	router.POST("/v1/responses", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	router.GET("/v1/responses", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	request := func(method, ua, version string) int {
		req := httptest.NewRequest(method, "/v1/responses", nil)
		req.Header.Set("User-Agent", ua)
		req.Header.Set("version", version)
		req.Header.Set("x-codex-window-id", "test")
		if method == http.MethodGet {
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", "websocket")
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec.Code
	}
	require.Equal(t, 204, request("POST", "codex-tui/0.179.0", ""))
	_, err = settings.SetCodexClientDefaults(t.Context(), service.CodexClientDefaults{MinCLIVersion: "0.180.0", MinDesktopVersion: "26.1224.1", AllowAppServerClients: true})
	require.NoError(t, err)
	for _, method := range []string{"POST", "GET"} {
		require.Equal(t, 403, request(method, "codex-tui/0.179.0", ""))
		require.Equal(t, 403, request(method, "Codex Desktop/0.180.0", "26.1223.1"))
		require.Equal(t, 204, request(method, "codex_sdk_ts/0.180.0", ""))
	}
	group.CodexClientPolicy = service.GroupCodexClientPolicy{Mode: "override", MinCLIVersion: "0.178.0"}
	require.Equal(t, 204, request("POST", "codex-tui/0.179.0", ""))
	require.Equal(t, 403, request("POST", "codex_sdk_ts/0.180.0", ""))
	group.CodexClientPolicy = service.GroupCodexClientPolicy{Mode: "override"}
	require.Equal(t, 204, request("POST", "codex-tui/0.170.0", ""), "空覆盖表示无版本下限，不重新继承")
	group.CodexClientPolicy.Mode = "inherit"
	group.CodexCLIOnly = false
	require.Equal(t, 204, request("POST", "curl/8", ""), "统一默认不能替分组开启限制")
}

// TestGroupCodexDefaultsUnavailable 验证默认规则不可读时拒绝继承请求，但不影响覆盖组或关闭组。
func TestGroupCodexDefaultsUnavailable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	settings := service.NewSettingService(fakeSettingRepo{values: map[string]string{service.SettingKeyCodexClientDefaults: "{bad"}}, &config.Config{})
	for _, tc := range []struct {
		group *service.Group // 选择继承、覆盖或关闭的分组。
		want  int            // 预期 HTTP 准入结果。
	}{
		{&service.Group{CodexCLIOnly: true}, 503},
		{&service.Group{CodexCLIOnly: true, CodexClientPolicy: service.GroupCodexClientPolicy{Mode: "override"}}, 204},
		{&service.Group{}, 204},
	} {
		router := gin.New()
		router.Use(func(c *gin.Context) { c.Set(string(ContextKeyAPIKey), &service.APIKey{Group: tc.group}); c.Next() })
		router.Use(GroupCodexCLIOnly(settings))
		router.POST("/v1/responses", func(c *gin.Context) { c.Status(http.StatusNoContent) })
		req := httptest.NewRequest("POST", "/v1/responses", nil)
		req.Header.Set("User-Agent", "codex-tui/0.179.0")
		req.Header.Set("x-codex-window-id", "test")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		require.Equal(t, tc.want, rec.Code)
		if tc.want == 503 {
			require.Contains(t, rec.Body.String(), "codex_defaults_unavailable")
			require.Contains(t, rec.Body.String(), "server_error")
		}
	}
}
