package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestLoadSchedulingStartupCleanup 验证默认保留启动清理，并支持 YAML 配置和环境变量覆盖。
func TestLoadSchedulingStartupCleanup(t *testing.T) {
	for name, tc := range map[string]struct {
		value string // YAML 中的开关值，空字符串表示未配置。
		env   string // 环境变量值，空字符串表示未配置。
		want  bool   // 加载后的预期启动清理开关。
	}{
		"unset":                  {want: false},
		"disabled":               {value: "false", want: false},
		"shared redis":           {value: "true", want: true},
		"env enabled":            {env: "true", want: true},
		"env disabled":           {env: "false", want: false},
		"env enables over YAML":  {value: "false", env: "true", want: true},
		"env disables over YAML": {value: "true", env: "false", want: false},
	} {
		t.Run(name, func(t *testing.T) {
			resetViperWithJWTSecret(t)
			t.Setenv("GATEWAY_SCHEDULING_SKIP_STARTUP_CLEANUP", tc.env)
			path := filepath.Join(t.TempDir(), "config.yaml")
			contents := "gateway:\n  scheduling: {}\n"
			if tc.value != "" {
				contents = "gateway:\n  scheduling:\n    skip_startup_cleanup: " + tc.value + "\n"
			}
			require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
			t.Setenv("CONFIG_FILE", path)
			cfg, err := Load()
			require.NoError(t, err)
			require.Equal(t, tc.want, cfg.Gateway.Scheduling.SkipStartupCleanup)
		})
	}
}
