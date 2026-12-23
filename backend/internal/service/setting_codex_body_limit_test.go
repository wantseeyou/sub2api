package service

import (
	"context"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// 并发冷请求只能触发一次查询；配置库暂时失败时不能放宽既有上限。
func TestCodexBodyLimitCache(t *testing.T) {
	repo := &panelRateLimitSettingRepo{values: map[string]string{SettingKeyCodexMaxBodySizeMiB: "8"}}
	s := NewSettingService(repo, &config.Config{})
	var wg sync.WaitGroup
	var results [16]int64
	for i := range results {
		wg.Go(func() {
			results[i] = s.GetCodexMaxBodySizeBytes(t.Context())
		})
	}
	wg.Wait()
	for _, got := range results {
		require.Equal(t, int64(8<<20), got)
	}
	require.Equal(t, 1, repo.getValueCalls)

	s.codexBodyLimitCache.Store(&cachedCodexBodyLimit{bytes: 8 << 20})
	repo.getValueErr = context.DeadlineExceeded
	require.Equal(t, int64(8<<20), s.GetCodexMaxBodySizeBytes(t.Context()))
	require.Equal(t, 2, repo.getValueCalls)
	s.codexBodyLimitCache.Store(nil)
	require.Equal(t, int64(64<<20), s.GetCodexMaxBodySizeBytes(t.Context()))
}
