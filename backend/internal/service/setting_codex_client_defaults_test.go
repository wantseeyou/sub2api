package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// codexDefaultsRepoStub 模拟持久化及冷读/保存竞争，不依赖真实数据库或等待 TTL。
type codexDefaultsRepoStub struct {
	SettingRepository                 // 不涉及的存储操作由测试保持未调用。
	mu                sync.Mutex      // 保护模拟存储和读写计数。
	raw               string          // 唯一默认规则记录。
	readErr           error           // 模拟数据库读取失败。
	writeErr          error           // 模拟提交失败。
	reads             int             // 实际数据库读取次数。
	writes            int             // 成功写入次数。
	readStarted       chan struct{}   // 冷读取得旧快照后的通知。
	releaseRead       <-chan struct{} // 允许被挂起的冷读返回。
}

// GetValue 返回受控存储快照，允许稳定复现慢旧读与新保存的竞争。
func (r *codexDefaultsRepoStub) GetValue(ctx context.Context, _ string) (string, error) {
	r.mu.Lock()
	r.reads++
	raw, err, started, release := r.raw, r.readErr, r.readStarted, r.releaseRead
	r.mu.Unlock()
	if started != nil {
		select {
		case started <- struct{}{}:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return raw, err
}

// Set 在提交失败时保持原记录，用于验证缓存不能提前发布新规则。
func (r *codexDefaultsRepoStub) Set(ctx context.Context, _ string, value string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if r.writeErr != nil {
		return r.writeErr
	}
	r.raw = value
	r.writes++
	return nil
}

// TestCodexClientDefaultsPersistence 验证缺省、缓存、更新回显与新进程从数据库恢复。
func TestCodexClientDefaultsPersistence(t *testing.T) {
	ctx := t.Context()
	repo := &codexDefaultsRepoStub{}
	svc := NewSettingService(repo, &config.Config{})
	empty, err := svc.GetCodexClientDefaults(ctx)
	require.NoError(t, err)
	require.Equal(t, CodexClientDefaults{}, empty)
	_, err = svc.GetCodexClientDefaults(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, repo.reads)
	want := CodexClientDefaults{MinCLIVersion: "0.179.0", MinDesktopVersion: "26.1223.1", AllowAppServerClients: true}
	saved, err := svc.SetCodexClientDefaults(ctx, CodexClientDefaults{MinCLIVersion: " 0.179.0 ", MinDesktopVersion: want.MinDesktopVersion, AllowAppServerClients: true})
	require.NoError(t, err)
	require.Equal(t, want, saved)
	got, err := svc.GetCodexClientDefaults(ctx)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, 1, repo.reads, "保存后直接发布新快照，不再逐组或逐 Key 失效")
	restarted := NewSettingService(repo, &config.Config{})
	got, err = restarted.GetCodexClientDefaults(ctx)
	require.NoError(t, err)
	require.Equal(t, want, got)
	for _, invalid := range []CodexClientDefaults{{MinCLIVersion: "bad"}, {MinDesktopVersion: "0.17"}} {
		_, err := svc.SetCodexClientDefaults(ctx, invalid)
		require.Error(t, err)
	}
	require.Equal(t, 1, repo.writes)
	repo.writeErr = errors.New("commit failed")
	_, err = svc.SetCodexClientDefaults(ctx, CodexClientDefaults{MinCLIVersion: "0.180.0"})
	require.Error(t, err)
	got, err = svc.GetCodexClientDefaults(ctx)
	require.NoError(t, err)
	require.Equal(t, want, got, "失败的提交不能替换缓存")
}

// TestCodexClientDefaultsReadFailures 验证缺少记录与真实读错误不同，过期规则读失败不会变成无限制。
func TestCodexClientDefaultsReadFailures(t *testing.T) {
	for _, tc := range []struct {
		name string // 数据库场景。
		raw  string // 持久化记录。
		err  error  // 数据库错误。
		ok   bool   // 是否属于合法缺省。
	}{
		{"missing", "", ErrSettingNotFound, true},
		{"database", "", errors.New("database unavailable"), false},
		{"invalid JSON", "{bad", nil, false},
		{"invalid version", `{"min_cli_version":"bad"}`, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := NewSettingService(&codexDefaultsRepoStub{raw: tc.raw, readErr: tc.err}, &config.Config{})
			_, err := svc.GetCodexClientDefaults(t.Context())
			require.Equal(t, tc.ok, err == nil)
		})
	}
	svc := NewSettingService(&codexDefaultsRepoStub{readErr: errors.New("offline")}, &config.Config{})
	svc.codexClientDefaultsCache.Store(&cachedCodexClientDefaults{value: CodexClientDefaults{MinCLIVersion: "0.180.0"}, expiresAt: time.Time{}})
	_, err := svc.GetCodexClientDefaults(t.Context())
	require.Error(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = NewSettingService(&codexDefaultsRepoStub{}, &config.Config{}).GetCodexClientDefaults(ctx)
	require.ErrorIs(t, err, context.Canceled)
}

// TestCodexClientDefaultsConcurrentSave 验证慢旧读不能在新保存完成后覆盖规则缓存。
func TestCodexClientDefaultsConcurrentSave(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release := make(chan struct{})
	repo := &codexDefaultsRepoStub{raw: `{"min_cli_version":"0.178.0"}`, readStarted: make(chan struct{}, 1), releaseRead: release}
	svc := NewSettingService(repo, &config.Config{})
	readDone := make(chan error, 1)
	go func() { _, err := svc.GetCodexClientDefaults(ctx); readDone <- err }()
	<-repo.readStarted
	saveDone := make(chan error, 1)
	go func() {
		_, err := svc.SetCodexClientDefaults(ctx, CodexClientDefaults{MinCLIVersion: "0.180.0"})
		saveDone <- err
	}()
	close(release)
	require.NoError(t, <-readDone)
	require.NoError(t, <-saveDone)
	got, err := svc.GetCodexClientDefaults(ctx)
	require.NoError(t, err)
	require.Equal(t, "0.180.0", got.MinCLIVersion)
}

// TestCodexClientDefaultsCrossInstanceRefresh 验证其他实例在缓存到期后读取共享数据库的新规则。
func TestCodexClientDefaultsCrossInstanceRefresh(t *testing.T) {
	repo := &codexDefaultsRepoStub{raw: `{"min_cli_version":"0.178.0"}`}
	writer, reader := NewSettingService(repo, &config.Config{}), NewSettingService(repo, &config.Config{})
	old, err := reader.GetCodexClientDefaults(t.Context())
	require.NoError(t, err)
	_, err = writer.SetCodexClientDefaults(t.Context(), CodexClientDefaults{MinCLIVersion: "0.180.0"})
	require.NoError(t, err)
	cached, err := reader.GetCodexClientDefaults(t.Context())
	require.NoError(t, err)
	require.Equal(t, old, cached)
	reader.codexClientDefaultsCache.Store(&cachedCodexClientDefaults{value: old, expiresAt: time.Time{}})
	latest, err := reader.GetCodexClientDefaults(t.Context())
	require.NoError(t, err)
	require.Equal(t, "0.180.0", latest.MinCLIVersion)
}

// TestResolveGroupCodexDefaults 验证整套继承/覆盖、空覆盖、旧数据和默认升级的语义。
func TestResolveGroupCodexDefaults(t *testing.T) {
	defaults := CodexClientDefaults{MinCLIVersion: "0.180.0", MinDesktopVersion: "26.1223.1", AllowAppServerClients: true}
	for _, tc := range []struct {
		name    string                 // 分组配置来源。
		policy  GroupCodexClientPolicy // 原始存储策略。
		inherit bool                   // 是否随统一规则变更。
	}{
		{"new group", GroupCodexClientPolicy{}, true},
		{"inherit ignores retained draft", GroupCodexClientPolicy{Mode: "inherit", MinCLIVersion: "0.170.0"}, true},
		{"override", GroupCodexClientPolicy{Mode: "override", MinCLIVersion: "0.170.0"}, false},
		{"empty override", GroupCodexClientPolicy{Mode: "override"}, false},
		{"legacy CLI", GroupCodexClientPolicy{MinCLIVersion: "0.170.0"}, false},
		{"legacy Desktop", GroupCodexClientPolicy{MinDesktopVersion: "26.1222.1"}, false},
		{"legacy app-server", GroupCodexClientPolicy{AllowAppServerClients: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.inherit, GroupCodexClientPolicyInherits(tc.policy))
			first := ResolveGroupCodexClientPolicy(tc.policy, defaults)
			if tc.inherit {
				require.Equal(t, defaults.MinCLIVersion, first.MinCLIVersion)
				require.Equal(t, defaults.MinDesktopVersion, first.MinDesktopVersion)
				require.True(t, first.AllowAppServerClients)
				next := ResolveGroupCodexClientPolicy(tc.policy, CodexClientDefaults{MinCLIVersion: "0.181.0"})
				require.Equal(t, "0.181.0", next.MinCLIVersion)
			} else {
				require.Equal(t, tc.policy, first)
			}
		})
	}
	_, err := normalizeGroupCodexClientPolicy(GroupCodexClientPolicy{Mode: "unknown"})
	require.Error(t, err)
}
