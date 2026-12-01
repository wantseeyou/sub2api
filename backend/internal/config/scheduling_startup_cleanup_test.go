package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestLoadSchedulingStartupCleanup 验证旧配置默认保留清理，并能从 YAML 关闭共享 Redis 的启动清理。
func TestLoadSchedulingStartupCleanup(t *testing.T) {
	for name, value := range map[string]string{"unset": "", "disabled": "false", "shared redis": "true"} {
		t.Run(name, func(t *testing.T) {
			resetViperWithJWTSecret(t)
			path := filepath.Join(t.TempDir(), "config.yaml")
			contents := "gateway:\n  scheduling: {}\n"
			if value != "" {
				contents = "gateway:\n  scheduling:\n    skip_startup_cleanup: " + value + "\n"
			}
			require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
			t.Setenv("CONFIG_FILE", path)
			cfg, err := Load()
			require.NoError(t, err)
			require.Equal(t, value == "true", cfg.Gateway.Scheduling.SkipStartupCleanup)
		})
	}
}
