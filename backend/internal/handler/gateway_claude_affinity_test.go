//go:build unit

package handler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/internal/testutil"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// claudeAffinitySlots 模拟主账号的排队边界，不依赖轮询时钟。
type claudeAffinitySlots struct {
	fakeConcurrencyCache       // 其他账号和用户并发保持空闲。
	busy                 bool  // 主账号是否已无并发槽。
	waiting              int   // 当前等待人数。
	contended            bool  // 最后一个等待名额是否在读取队列后被其他请求抢走。
	queued               int64 // 最近一次实际入队的账号。
}

// AcquireAccountSlot 让只有主账号可能遇到抢槽失败。
func (s *claudeAffinitySlots) AcquireAccountSlot(_ context.Context, id int64, _ int, _ string) (bool, error) {
	return id != 1 || !s.busy, nil
}

// GetAccountWaitingCount 提供恰好达到上限前后的队列快照。
func (s *claudeAffinitySlots) GetAccountWaitingCount(context.Context, int64) (int, error) {
	return s.waiting, nil
}

// IncrementAccountWaitCount 模拟成功排队后立即有槽位可用。
func (s *claudeAffinitySlots) IncrementAccountWaitCount(_ context.Context, id int64, limit int) (bool, error) {
	if s.waiting >= limit || s.contended {
		return false, nil
	}
	s.queued = id
	s.busy = false
	return true, nil
}

// TestGatewayMessagesClaudeCodeAffinity 通过 Messages 入口和 Redis 脚本校验连续请求实际发往的账号。
func TestGatewayMessagesClaudeCodeAffinity(t *testing.T) {
	for _, batch := range []bool{true, false} {
		t.Run(fmt.Sprintf("batch=%t", batch), func(t *testing.T) {
			group := &service.Group{ID: 71, Hydrated: true, Platform: service.PlatformAnthropic, Status: service.StatusActive,
				RateMultiplier: 1, SubscriptionType: service.SubscriptionTypeStandard, ModelRoutingEnabled: true,
				ModelRouting: map[string][]int64{"claude-haiku-4-5": {2}},
			}
			// 用优先级变化确定性模拟两个账号的负载排序翻转。
			newAccount := func(id int64) *service.Account {
				rate := 0.1
				return &service.Account{ID: id, Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey,
					Status: service.StatusActive, Schedulable: true, Concurrency: 1, Priority: int(id), RateMultiplier: &rate,
					Credentials: map[string]any{"api_key": "test-key"}, Extra: map[string]any{"anthropic_passthrough": true},
					GroupIDs: []int64{group.ID}, AccountGroups: []service.AccountGroup{{AccountID: id, GroupID: group.ID}},
				}
			}
			a, b := newAccount(1), newAccount(2)
			snapshot := service.NewSchedulerSnapshotService(&fakeSchedulerCache{accounts: []*service.Account{a, b}}, nil, nil, nil, nil)
			// 每次转发使用独立响应体，避免上一次读取影响后续轮次。
			ok := func() *http.Response {
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(`{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))}
			}
			upstream := &stickyWritebackUpstream{responses: map[int64]func() *http.Response{1: ok, 2: ok}}
			cfg := &config.Config{RunMode: config.RunModeSimple}
			cfg.Gateway.Scheduling = config.GatewaySchedulingConfig{LoadBatchEnabled: batch, StickySessionMaxWaiting: 3,
				StickySessionWaitTimeout: time.Second, FallbackMaxWaiting: 5, FallbackWaitTimeout: time.Second}
			slots := &claudeAffinitySlots{}
			concurrency := service.NewConcurrencyService(slots)
			cache := testutil.NewRedisGatewayCache(t)
			gw := service.NewGatewayService(nil, &fakeGroupRepo{group: group}, nil, nil, nil, nil, nil, cache, cfg,
				snapshot, concurrency, service.NewBillingService(cfg, nil), nil, nil, nil, upstream,
				&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
			billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billing.Stop)
			h := &GatewayHandler{gatewayService: gw, billingCacheService: billing, cfg: cfg, maxAccountSwitches: 1,
				settingService:    service.NewSettingService(&settingHandlerPublicRepoStub{}, cfg),
				concurrencyHelper: NewConcurrencyHelper(concurrency, SSEPingFormatClaude, 0)}
			const sonnet = "claude-sonnet-4-5"
			const messages = "/v1/messages"
			const countTokens = messages + "/count_tokens"
			// 同一个主会话下允许子任务使用不同 metadata，校验实际转发而非只看 Redis。
			request := func(path string, user int64, session, agent, metadata, model string, want ...int64) {
				t.Helper()
				body := fmt.Sprintf(`{"model":%q,"max_tokens":16,"metadata":{"user_id":%q},"system":[{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."}],"messages":[{"role":"user","content":"test"}]}`, model, metadata)
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
				c.Request.Header.Set("Content-Type", "application/json")
				c.Request.Header.Set("User-Agent", "claude-cli/2.1.100")
				c.Request.Header.Set("X-App", "cli")
				c.Request.Header.Set("Anthropic-Beta", "claude-code-20250219")
				c.Request.Header.Set("Anthropic-Version", "2023-06-01")
				c.Request.Header.Set("X-Claude-Code-Session-Id", session)
				c.Request.Header.Set("X-Claude-Code-Agent-Id", agent)
				key := &service.APIKey{ID: 99, UserID: user, GroupID: &group.ID, Group: group, User: &service.User{ID: user, Balance: 100}}
				c.Set(string(middleware.ContextKeyAPIKey), key)
				c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: user})
				upstream.seen = nil
				if path == countTokens {
					h.CountTokens(c)
				} else {
					h.Messages(c)
				}
				require.True(t, service.IsClaudeCodeClient(c.Request.Context()))
				if len(want) == 0 {
					require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
					require.Contains(t, rec.Body.String(), gatewayQueueFullCode)
					require.Empty(t, upstream.seen)
					return
				}
				require.Equal(t, 200, rec.Code, rec.Body.String())
				require.Equal(t, want, upstream.seen, "path=%s session=%s agent=%s model=%s", path, session, agent, model)
			}
			// 连续消息复用相同请求入口，允许上游错误后切换账号。
			send := func(user int64, session, agent, metadata, model string, want ...int64) {
				t.Helper()
				request(messages, user, session, agent, metadata, model, want...)
			}
			const root = `{"device_id":"device","session_id":"root"}`
			const sub = `{"device_id":"device","parent_session_id":"root","session_id":"sub"}`
			// 旧键存在也不能影响两级调度，计数和转发均不得覆盖它。
			require.NoError(t, cache.SetSessionAccountID(t.Context(), group.ID, "root", 2, time.Hour))
			send(7, "root", "", root, sonnet, 1)
			a.Priority = 3
			request(countTokens, 7, "root", "", root, sonnet, 1)
			request(countTokens, 7, "root", "counted", root, "claude-haiku-4-5", 2)
			send(7, "root", "counted", root, sonnet, 1)
			send(7, "root", "worker", sub, sonnet, 1)
			send(7, "", "", sub, sonnet, 1)
			send(7, "other", "", root, sonnet, 2)
			send(8, "root", "", root, sonnet, 2)
			slots.busy, slots.waiting = true, 2
			send(7, "root", "queued", root, sonnet, 1)
			require.Equal(t, a.ID, slots.queued)
			slots.busy, slots.contended = true, true
			send(7, "root", "contended", sub, sonnet, 2)
			b.Schedulable = false
			send(7, "root", "", root, sonnet)
			b.Schedulable = true
			slots.contended = false
			slots.busy, slots.waiting = true, 3
			send(7, "root", "worker", sub, sonnet, 2)
			send(7, "root", "", root, sonnet, 2)
			slots.busy = false
			send(7, "root", "", root, sonnet, 1)
			send(7, "root", "", root, "claude-haiku-4-5", 2)
			send(7, "root", "sibling", root, sonnet, 1)
			until := time.Now().Add(time.Hour)
			a.TempUnschedulableUntil = &until
			send(7, "root", "", root, sonnet, 2)
			a.TempUnschedulableUntil = nil
			send(7, "root", "", root, sonnet, 1)
			a.Priority = 1
			request(countTokens, 7, "root", "worker", root, sonnet, 2)
			send(7, "root", "worker", root, sonnet, 2)
			send(7, "root", "", root, sonnet, 1)
			group.ProfitControlEnabled, group.ProfitMinMargin = true, 0.5
			*a.RateMultiplier = 0.8
			send(7, "root", "", root, sonnet, 2)
			*a.RateMultiplier = 0.1
			send(7, "root", "", root, sonnet, 1)
			// 冷启动时第一跳失败，后续请求应命中最终成功账号。
			upstream.responses[1] = func() *http.Response {
				return &http.Response{StatusCode: 500, Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"api_error","message":"upstream failure"}}`))}
			}
			send(7, "fresh", "", root, sonnet, 1, 2)
			upstream.responses[1] = ok
			send(7, "fresh", "", root, sonnet, 2)
			a.Schedulable = false
			send(7, "root", "", root, sonnet, 2)
			a.Schedulable = true
			send(7, "root", "", root, sonnet, 2)
			old, err := cache.GetSessionAccountID(t.Context(), group.ID, "root")
			require.NoError(t, err)
			require.Equal(t, int64(2), old)
		})
	}
}
