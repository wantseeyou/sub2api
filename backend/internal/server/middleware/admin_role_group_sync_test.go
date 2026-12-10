//go:build unit

package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// TestRoleGroupSyncPermissions 验证自动同步名称同时需要编辑和探测权限，预览仅需探测权限。
func TestRoleGroupSyncPermissions(t *testing.T) {
	for _, tc := range []struct {
		name        string   // 权限组合名称。
		permissions []string // 本次请求的授权集合。
		allowed     bool     // 是否允许修改同步设置。
	}{
		{"update only", []string{"accounts.update"}, false},
		{"test only", []string{"accounts.test"}, false},
		{"both", []string{"accounts.update", "accounts.test"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			role := &adminaccess.RoleAccess{Permissions: tc.permissions}
			router := gin.New()
			router.PUT("/api/v1/admin/accounts/:id", func(c *gin.Context) {
				c.Request = c.Request.WithContext(adminaccess.WithRole(c.Request.Context(), role))
				if authorizeRoleRequest(c, nil) {
					c.Status(http.StatusNoContent)
				}
			})
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPut, "/api/v1/admin/accounts/1", strings.NewReader("{\"upstream_billing_group_sync_enabled\":true}"))
			router.ServeHTTP(recorder, request)
			if tc.allowed {
				require.Equal(t, http.StatusNoContent, recorder.Code)
			} else {
				require.Equal(t, http.StatusForbidden, recorder.Code)
			}
		})
	}
	require.Equal(t, []string{"accounts.test"}, adminaccess.RoleRoutePermissions(http.MethodPost, "/api/v1/admin/accounts/upstream-billing-probe/group-preview"))
}

// TestRoleAccountModelAllowlistPermissions 验证 Ollama 扩展模型白名单不能绕过凭证模型字段的同级授权。
func TestRoleAccountModelAllowlistPermissions(t *testing.T) {
	for _, tc := range []struct {
		name        string   // 角色权限组合。
		permissions []string // 当前请求可使用的权限。
		status      int      // 白名单更新应返回的状态。
	}{
		{"configuration only", []string{"accounts.configuration"}, http.StatusForbidden},
		{"model write", []string{"accounts.models.write"}, http.StatusNoContent},
		{"configuration and model write", []string{"accounts.configuration", "accounts.models.write"}, http.StatusNoContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, value := range []string{`["qwen3.5:397b-cloud"]`, "[]", "null"} {
				role := &adminaccess.RoleAccess{Permissions: tc.permissions}
				router := gin.New()
				router.PUT("/api/v1/admin/accounts/:id", func(c *gin.Context) {
					c.Request = c.Request.WithContext(adminaccess.WithRole(c.Request.Context(), role))
					if authorizeRoleRequest(c, nil) {
						c.Status(http.StatusNoContent)
					}
				})
				recorder := httptest.NewRecorder()
				request := httptest.NewRequest(http.MethodPut, "/api/v1/admin/accounts/1", strings.NewReader(`{"extra":{"allowed_models":`+value+`}}`))
				router.ServeHTTP(recorder, request)
				require.Equal(t, tc.status, recorder.Code, value)
			}
		})
	}
}

// TestRoleRiskControlAccountSearchPermissions 验证风控账号搜索精确授权，未授权角色与未登记路由仍被拒绝。
func TestRoleRiskControlAccountSearchPermissions(t *testing.T) {
	const searchPath = "/api/v1/admin/risk-control/accounts/search"
	require.Equal(t, []string{"risk_control.read"}, adminaccess.RoleRoutePermissions(http.MethodGet, searchPath))
	for _, tc := range []struct {
		name        string   // 授权与路由边界场景。
		permissions []string // 当前角色的显式权限。
		path        string   // 注册到 Gin 的精确接口。
		status      int      // 权限中间件的预期结果。
	}{
		{"read allowed", []string{"risk_control.read"}, searchPath, http.StatusNoContent},
		{"no permission", nil, searchPath, http.StatusForbidden},
		{"execute only", []string{"risk_control.execute"}, searchPath, http.StatusForbidden},
		{"unknown route", []string{"risk_control.read"}, "/api/v1/admin/risk-control/accounts/unknown", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			role := &adminaccess.RoleAccess{Permissions: tc.permissions}
			router := gin.New()
			router.GET(tc.path, func(c *gin.Context) {
				c.Request = c.Request.WithContext(adminaccess.WithRole(c.Request.Context(), role))
				if authorizeRoleRequest(c, nil) {
					c.Status(http.StatusNoContent)
				}
			})
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, tc.path, nil))
			require.Equal(t, tc.status, recorder.Code)
		})
	}
}
