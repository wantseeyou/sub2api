//go:build unit

package repository

import (
	"context"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// TestClaudeCodeBindingAtomicity 验证实际 Redis 命令只有一个首次占用者，迟到的写入不续期也不覆盖新绑定。
func TestClaudeCodeBindingAtomicity(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache := &gatewayCache{rdb: client}
	ctx := t.Context()
	const root, child = "9:1:root", "9:1:root:agent"
	_, _, err := cache.GetClaudeCodeBinding(ctx, child, root)
	require.ErrorIs(t, err, service.ErrStickySessionNotFound)
	// 同账号并发首访也必须严格区分创建者与复用者。
	var wg sync.WaitGroup
	var wins [2]bool
	var errs [2]error
	for i := range wins {
		wg.Go(func() { wins[i], errs[i] = cache.CreateClaudeCodeBinding(ctx, root, 1, time.Hour) })
	}
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.NotEqual(t, wins[0], wins[1])
	id, inherited, err := cache.GetClaudeCodeBinding(ctx, child, root)
	require.NoError(t, err)
	require.True(t, inherited)
	require.Equal(t, int64(1), id)
	require.NoError(t, cache.CommitClaudeCodeBinding(ctx, child, 1, 0, time.Hour))
	require.NoError(t, cache.CommitClaudeCodeBinding(ctx, child, 2, 1, time.Hour))
	server.FastForward(30 * time.Minute)
	require.NoError(t, cache.CommitClaudeCodeBinding(ctx, child, 3, 1, time.Hour))
	id, inherited, err = cache.GetClaudeCodeBinding(ctx, child, root)
	require.NoError(t, err)
	require.False(t, inherited)
	require.Equal(t, int64(2), id)
	require.Equal(t, 30*time.Minute, server.TTL(claudeCodeSessionPrefix+child))
	require.NoError(t, cache.CommitClaudeCodeBinding(ctx, root, 1, 1, time.Hour))
	server.FastForward(31 * time.Minute)
	id, inherited, err = cache.GetClaudeCodeBinding(ctx, child, root)
	require.NoError(t, err)
	require.True(t, inherited)
	require.Equal(t, int64(1), id)
	// 子键损坏不是子键缺失，禁止据此用父账号覆盖未知绑定。
	require.NoError(t, server.Set(claudeCodeSessionPrefix+child, "bad"))
	_, _, err = cache.GetClaudeCodeBinding(ctx, child, root)
	require.Error(t, err)
	require.NotErrorIs(t, err, service.ErrStickySessionNotFound)
}

// TestClaudeCodeAffinityLifecycle 用真实缓存复现请求在选号、抢槽和转发完成间交错执行的边界。
func TestClaudeCodeAffinityLifecycle(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	gw := service.NewGatewayService(nil, nil, nil, nil, nil, nil, nil, NewGatewayCache(client), &config.Config{},
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	ctx := service.SetClaudeCodeClient(t.Context(), true)
	group := &service.Group{ID: 9, Platform: service.PlatformAnthropic}
	key := &service.APIKey{UserID: 7, GroupID: &group.ID, Group: group}
	// 每次请求独立读取快照，调度过程中不共享可变状态。
	lookup := func(ctx context.Context, session, agent string) *service.ClaudeCodeAffinity {
		c := &gin.Context{Request: httptest.NewRequestWithContext(ctx, "POST", "/v1/messages", nil)}
		c.Request.Header.Set("X-Claude-Code-Session-Id", session)
		c.Request.Header.Set("X-Claude-Code-Agent-Id", agent)
		return gw.ResolveClaudeCodeAffinity(c, key, "")
	}
	require.Nil(t, lookup(t.Context(), "root", ""))
	require.Nil(t, lookup(ctx, "", "agent"))
	require.Nil(t, lookup(context.WithValue(ctx, ctxkey.ForcePlatform, service.PlatformAntigravity), "root", ""))
	require.Nil(t, lookup(service.WithCompositeCandidatePlatforms(ctx, []string{service.PlatformAnthropic, service.PlatformOpenAI}), "root", ""))
	group.Platform = service.PlatformGemini
	require.Nil(t, lookup(ctx, "root", ""))
	key.Group = nil
	require.Nil(t, lookup(ctx, "root", ""), "分组目标未知时不能推断为 Anthropic")
	key.GroupID = nil
	require.NotNil(t, lookup(ctx, "root", ""), "无分组请求默认走原生 Anthropic")
	key.Group, key.GroupID = group, &group.ID
	group.Platform = service.PlatformAnthropic
	first, other := lookup(ctx, "root", ""), lookup(ctx, "root", "")
	require.NotNil(t, first)
	require.NotNil(t, other)
	require.NoError(t, first.BindOnAdmission(ctx, 1))
	require.NoError(t, other.BindOnAdmission(ctx, 1))
	require.NoError(t, gw.CommitClaudeCodeAffinity(ctx, other, 2))
	require.Equal(t, int64(1), lookup(ctx, "root", "").BoundAccountID())
	require.NoError(t, gw.CommitClaudeCodeAffinity(ctx, first, 3))
	require.Equal(t, int64(3), lookup(ctx, "root", "").BoundAccountID())
	group.ID = 10
	require.Zero(t, lookup(ctx, "root", "").BoundAccountID())
	group.ID = 9
	child := lookup(ctx, "root", "agent")
	require.True(t, child.Prefers(3))
	require.Zero(t, child.BoundAccountID(), "仅继承不能触发已有会话计费")
	require.NoError(t, child.BindOnAdmission(ctx, 3))
	older, newer := lookup(ctx, "root", "agent"), lookup(ctx, "root", "agent")
	require.NoError(t, gw.CommitClaudeCodeAffinity(ctx, newer, 4))
	require.NoError(t, gw.CommitClaudeCodeAffinity(ctx, older, 5))
	require.Equal(t, int64(4), lookup(ctx, "root", "agent").BoundAccountID())
	require.Equal(t, int64(3), lookup(ctx, "root", "").BoundAccountID())
	// Redis 暂时不可读时，只允许填空；恢复后不能覆盖真实旧值。
	server.SetError("ERR unavailable")
	missed := lookup(ctx, "root", "")
	require.NotNil(t, missed)
	require.Zero(t, missed.BoundAccountID())
	require.Error(t, missed.BindOnAdmission(ctx, 6))
	server.SetError("")
	require.NoError(t, gw.CommitClaudeCodeAffinity(ctx, missed, 6))
	require.Equal(t, int64(3), lookup(ctx, "root", "").BoundAccountID())
	server.FastForward(time.Hour)
	require.Zero(t, lookup(ctx, "root", "").BoundAccountID())
	require.Zero(t, lookup(ctx, "root", "agent").BoundAccountID())
}
