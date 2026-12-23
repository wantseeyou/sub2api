package admin

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 校验旧库缺省值、保存回显和运行时缓存一致，旧客户端只更新其他字段时不能重置上限。
func TestAdminCodexBodyLimit(t *testing.T) {
	const key = service.SettingKeyCodexMaxBodySizeMiB
	h, repo := newStepUpSwitchTestHandler(t, map[string]string{})
	get := func() int64 {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/admin/settings", nil)
		h.GetSettings(c)
		require.Equal(t, http.StatusOK, rec.Code)
		return gjson.GetBytes(rec.Body.Bytes(), "data."+key).Int()
	}
	require.Equal(t, int64(64), get())
	require.Equal(t, int64(64<<20), h.settingService.GetCodexMaxBodySizeBytes(t.Context()))
	for _, size := range []int64{1, 256, 32} {
		rec := doUpdateSettings(t, h, map[string]any{key: size}, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, size, gjson.GetBytes(rec.Body.Bytes(), "data."+key).Int())
		require.Equal(t, strconv.FormatInt(size, 10), repo.values[key])
		require.Equal(t, size, get())
		require.Equal(t, size<<20, h.settingService.GetCodexMaxBodySizeBytes(t.Context()))
	}

	rec := doUpdateSettings(t, h, map[string]any{"site_name": "Gateway"}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotContains(t, repo.lastUpdates, key)
	require.Equal(t, int64(32<<20), h.settingService.GetCodexMaxBodySizeBytes(t.Context()))
	for _, invalid := range []any{nil, 0, -1, 257, 1.5, "64"} {
		rec := doUpdateSettings(t, h, map[string]any{key: invalid}, nil)
		require.Equal(t, http.StatusBadRequest, rec.Code, "limit: %v", invalid)
		require.Equal(t, "32", repo.values[key])
	}
}

// 存量非法值不能变成无限制，也不能导致后台显示与入口执行不同的上限。
func TestInvalidStoredCodexBodyLimit(t *testing.T) {
	for _, stored := range []string{"0", "-2", "999", "invalid"} {
		h, _ := newStepUpSwitchTestHandler(t, map[string]string{service.SettingKeyCodexMaxBodySizeMiB: stored})
		settings, err := h.settingService.GetAllSettings(t.Context())
		require.NoError(t, err)
		require.Equal(t, 64, settings.CodexMaxBodySizeMiB)
		require.Equal(t, int64(64<<20), h.settingService.GetCodexMaxBodySizeBytes(t.Context()))
	}
}
