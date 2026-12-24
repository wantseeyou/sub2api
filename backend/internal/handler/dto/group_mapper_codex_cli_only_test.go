package dto

import (
	"encoding/json"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// TestGroupMapperExposesCodexCLIOnly 验证管理员编辑回读和用户可见的分组客户端限制。
func TestGroupMapperExposesCodexCLIOnly(t *testing.T) {
	group := &service.Group{ID: 42, CodexCLIOnly: true, CodexClientPolicy: service.GroupCodexClientPolicy{MinCLIVersion: "0.178.0", MinDesktopVersion: "26.1223.1", AllowAppServerClients: true}}
	for _, mapped := range []any{GroupFromService(group), GroupFromServiceAdmin(group)} {
		payload, err := json.Marshal(mapped)
		require.NoError(t, err)
		require.Contains(t, string(payload), `"codex_cli_only":true`)
		require.Contains(t, string(payload), `"min_cli_version":"0.178.0"`)
		require.Contains(t, string(payload), `"min_desktop_version":"26.1223.1"`)
		require.Contains(t, string(payload), `"allow_app_server_clients":true`)
	}
}
