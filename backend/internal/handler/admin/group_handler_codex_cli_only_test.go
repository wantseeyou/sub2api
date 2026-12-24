package admin

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestGroupRequestsDecodeCodexCLIOnly 验证创建开关和更新的缺省、开启、关闭三态契约。
func TestGroupRequestsDecodeCodexCLIOnly(t *testing.T) {
	var create CreateGroupRequest
	require.NoError(t, json.Unmarshal([]byte(`{"name":"codex","codex_cli_only":true}`), &create))
	require.True(t, create.CodexCLIOnly)
	var policyUpdate UpdateGroupRequest
	require.NoError(t, json.Unmarshal([]byte(`{"codex_client_policy":{"min_cli_version":"0.178.0","min_desktop_version":"26.1223.1","allow_app_server_clients":true}}`), &policyUpdate))
	require.NotNil(t, policyUpdate.CodexClientPolicy)
	require.Equal(t, "0.178.0", policyUpdate.CodexClientPolicy.MinCLIVersion)
	require.Equal(t, "26.1223.1", policyUpdate.CodexClientPolicy.MinDesktopVersion)
	require.True(t, policyUpdate.CodexClientPolicy.AllowAppServerClients)
	var omitted UpdateGroupRequest
	require.NoError(t, json.Unmarshal([]byte(`{}`), &omitted))
	require.Nil(t, omitted.CodexCLIOnly)
	require.Nil(t, omitted.CodexClientPolicy)
	var reset UpdateGroupRequest
	require.NoError(t, json.Unmarshal([]byte(`{"codex_client_policy":{}}`), &reset))
	require.NotNil(t, reset.CodexClientPolicy)
	require.Empty(t, reset.CodexClientPolicy.MinCLIVersion)
	require.False(t, reset.CodexClientPolicy.AllowAppServerClients)
	for _, value := range []string{"true", "false"} {
		var update UpdateGroupRequest
		require.NoError(t, json.Unmarshal([]byte(`{"codex_cli_only":`+value+`}`), &update))
		require.NotNil(t, update.CodexCLIOnly)
		require.Equal(t, value == "true", *update.CodexCLIOnly)
	}
	for _, value := range []string{`"true"`, "1", "[]"} {
		var invalid UpdateGroupRequest
		require.Error(t, json.Unmarshal([]byte(`{"codex_cli_only":`+value+`}`), &invalid))
	}
}
