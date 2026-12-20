package config

import (
	"strings"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

// 验证真实 YAML 下排除列表不会因类型错误或字段拼写而变为空列表。
func TestRequestArchiveConfig(t *testing.T) {
	for _, tc := range []struct {
		section string // 模拟配置文件的归档段。
		enabled bool   // 仅合法且显式开启的配置应采集。
	}{
		{"{}", false},
		{"{enabled: true, directory: /private/input, exclude_user_ids: [7, 7, 8]}", true},
		{"{enabled: true, directory: /private/input, exclude_user_ids: []}", true},
		{"{enabled: true, directory: /private/input, exclude_user_ids: null}", false},
		{"{enabled: true, directory: /private/input, exclude_user_id: [7]}", false},
		{"{enabled: true, directory: /private/input, exclude_user_ids: [1, broken]}", false},
		{"{enabled: true, directory: /private/input, exclude_user_ids: [0]}", false},
		{"{enabled: true, directory: /private/input, retention_days: 0}", false},
		{"{enabled: true, directory: relative}", false},
		{"{enabled: true, directory: /}", false},
		{"bad", false},
	} {
		v := viper.New()
		v.SetConfigType("yaml")
		require.NoError(t, v.ReadConfig(strings.NewReader("request_archive: "+tc.section)))
		var cfg Config
		require.NoError(t, v.Unmarshal(&cfg))
		got := readRequestArchive(v.Get("request_archive"))
		require.Equal(t, tc.enabled, got.Enabled, tc.section)
		if tc.enabled {
			require.Equal(t, 7, got.RetentionDays)
			if strings.Contains(tc.section, "[7, 7") {
				require.Equal(t, []int64{7, 7, 8}, got.ExcludeUserIDs)
			}
		}
	}
	require.False(t, readRequestArchive(nil).Enabled)
}
