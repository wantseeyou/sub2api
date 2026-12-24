package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// codexDefaultsHandlerRepo 保留原设置夹具的读协议，只为新独立写接口提供存储。
type codexDefaultsHandlerRepo struct {
	*settingHandlerRepoStub // 共用可检查的设置记录。
}

// Set 模拟独立默认规则保存，不把新接口绑定到系统设置整表更新。
func (r *codexDefaultsHandlerRepo) Set(_ context.Context, key, value string) error {
	r.values[key] = value
	return nil
}

// TestAdminCodexClientDefaults 验证默认规则的读写协议、非法请求和独立设置存储。
func TestAdminCodexClientDefaults(t *testing.T) {
	h, repo := newStepUpSwitchTestHandler(t, map[string]string{})
	h.settingService = service.NewSettingService(&codexDefaultsHandlerRepo{repo}, &config.Config{})
	router := gin.New()
	router.GET("/defaults", h.GetCodexClientDefaults)
	router.PUT("/defaults", h.UpdateCodexClientDefaults)
	for _, body := range []string{"null", "{}", "{bad", `{"min_cli_version":"bad","min_desktop_version":"","allow_app_server_clients":false}`, `{"min_cli_version":"","min_desktop_version":"0.17","allow_app_server_clients":false}`} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/defaults", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(rec, req)
		require.Equal(t, 400, rec.Code, rec.Body.String())
	}
	require.Empty(t, repo.values)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/defaults", strings.NewReader(`{"min_cli_version":" 0.180.0 ","min_desktop_version":"26.1223.1","allow_app_server_clients":true,"codex_cli_only":true}`))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Equal(t, "0.180.0", gjson.GetBytes(rec.Body.Bytes(), "data.min_cli_version").String())
	require.Len(t, repo.values, 1)
	require.NotContains(t, repo.values[service.SettingKeyCodexClientDefaults], "codex_cli_only", "统一规则不能包含启用分组的开关")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/defaults", nil))
	require.Equal(t, 200, rec.Code)
	require.Equal(t, "0.180.0", gjson.GetBytes(rec.Body.Bytes(), "data.min_cli_version").String())
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/defaults", strings.NewReader(`{"min_cli_version":"","min_desktop_version":"","allow_app_server_clients":false}`))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.False(t, gjson.GetBytes(rec.Body.Bytes(), "data.allow_app_server_clients").Bool())
	require.Empty(t, gjson.GetBytes(rec.Body.Bytes(), "data.min_cli_version").String())
}
