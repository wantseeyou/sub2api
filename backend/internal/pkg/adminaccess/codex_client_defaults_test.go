package adminaccess

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestCodexClientDefaultsPermissions 验证分组可读默认规则，只有系统设置写权限才能修改全局策略。
func TestCodexClientDefaultsPermissions(t *testing.T) {
	require.Equal(t, []string{"groups.read"}, RoleRoutePermissions("GET", "/api/v1/admin/groups/codex-client-defaults"))
	require.Equal(t, []string{"settings.update"}, RoleRoutePermissions("PUT", "/api/v1/admin/settings/codex-client-defaults"))
	readOnly := Policy{GlobalPermissions: []string{"groups.read"}}
	require.True(t, RouteAllowed(readOnly, "GET", "/api/v1/admin/groups/codex-client-defaults"))
	require.False(t, RouteAllowed(readOnly, "PUT", "/api/v1/admin/settings/codex-client-defaults"))
}
