//go:build unit

package service

import (
	"errors"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// TestProvideConcurrencyServiceStartupCleanup 验证默认启动清理和共享 Redis 跳过清理的行为。
func TestProvideConcurrencyServiceStartupCleanup(t *testing.T) {
	shared := &config.Config{}
	shared.Gateway.Scheduling.SkipStartupCleanup = true
	for name, cfg := range map[string]*config.Config{
		"nil config preserves cleanup":     nil,
		"default config preserves cleanup": {},
		"shared redis skips cleanup":       shared,
	} {
		t.Run(name, func(t *testing.T) {
			cache := &trackingConcurrencyCache{}
			svc := ProvideConcurrencyService(cache, nil, cfg)
			require.NotNil(t, svc)
			if cfg != nil && cfg.Gateway.Scheduling.SkipStartupCleanup {
				require.Empty(t, cache.cleanupPrefix)
			} else {
				require.Equal(t, RequestIDPrefix(), cache.cleanupPrefix)
			}
		})
	}
}

// TestProvideConcurrencyServiceCleanupFailure 验证默认启动清理失败仍保留原有告警后继续启动的行为。
func TestProvideConcurrencyServiceCleanupFailure(t *testing.T) {
	cache := &trackingConcurrencyCache{
		stubConcurrencyCacheForTest: stubConcurrencyCacheForTest{cleanupErr: errors.New("redis unavailable")},
	}
	require.NotNil(t, ProvideConcurrencyService(cache, nil, nil))
	require.Equal(t, RequestIDPrefix(), cache.cleanupPrefix)
}
