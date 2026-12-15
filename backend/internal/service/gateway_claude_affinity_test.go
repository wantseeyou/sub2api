//go:build unit

package service

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// TestClaudeCodeSessionIDs 验证请求头优先级、旧版兼容和无明确父子关系时的回退边界。
func TestClaudeCodeSessionIDs(t *testing.T) {
	const legacyID = "01234567-89ab-cdef-0123-456789abcdef"
	const child = `{"device_id":"d","session_id":"sub","parent_session_id":"root"}`
	const plain = `{"device_id":"d","session_id":"other"}`
	for _, tc := range []struct {
		name           string // 识别场景。
		session, agent string // 请求头中的会话和代理标识。
		metadata       string // 原始 metadata.user_id。
		root, task     string // 期望的主会话和子任务标识。
	}{
		{"headers win", " main ", " worker ", child, "main", "worker"},
		{"metadata only", "", "", child, "root", "sub"},
		{"agent plus parent", "", "worker", child, "root", "worker"},
		{"different metadata is not an agent", "root", "", plain, "root", ""},
		{"same parent and child", "", "", `{"device_id":"d","session_id":"r","parent_session_id":"r"}`, "r", ""},
		{"legacy", "", "", "user_" + strings.Repeat("a", 64) + "_account__session_" + legacyID, legacyID, ""},
		{"invalid header fallback", strings.Repeat("a", 256), "bad\x7fvalue", plain, "other", ""},
		{"no identity", "", "", "{", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &gin.Context{Request: httptest.NewRequest("POST", "/v1/messages", nil)}
			c.Request.Header.Set("X-Claude-Code-Session-Id", tc.session)
			c.Request.Header.Set("X-Claude-Code-Agent-Id", tc.agent)
			root, agent := claudeCodeSessionIDs(c, tc.metadata)
			require.Equal(t, tc.root, root)
			require.Equal(t, tc.task, agent)
		})
	}
}

// claudeSessionLimit 记录 OAuth 账号实际使用的会话配额键，并模拟主账号名额耗尽。
type claudeSessionLimit struct {
	SessionLimitCache        // 仅使用本测试覆盖的注册操作。
	full              bool   // 主账号是否拒绝新会话。
	registered        string // 最近一次尝试注册的会话标识。
}

// RegisterSession 复现 max_sessions 拒绝新会话，检查分流时仍保留独立的会话标识。
func (l *claudeSessionLimit) RegisterSession(_ context.Context, id int64, session string, _ int, _ time.Duration) (bool, error) {
	l.registered = session
	return id != 1 || !l.full, nil
}

// TestClaudeCodeAffinityLimits 验证首选账号不放宽新子任务的配额，已绑定会话仍按原策略使用预留。
func TestClaudeCodeAffinityLimits(t *testing.T) {
	group := &Group{ID: 9, Hydrated: true, Status: StatusActive, Platform: PlatformAnthropic}
	repo := &mockAccountRepoForPlatform{accountsByID: map[int64]*Account{}, accounts: []Account{
		{ID: 1, Type: AccountTypeOAuth, Platform: PlatformAnthropic, Status: StatusActive, Schedulable: true, Concurrency: 2, Priority: 2, GroupIDs: []int64{group.ID}, Extra: map[string]any{"base_rpm": 10, "rpm_sticky_buffer": 2, "window_cost_limit": 100, "max_sessions": 1}},
		{ID: 2, Type: AccountTypeOAuth, Platform: PlatformAnthropic, Status: StatusActive, Schedulable: true, Concurrency: 2, Priority: 1, GroupIDs: []int64{group.ID}},
	}}
	repo.accountsByID[1] = &repo.accounts[0]
	for _, batch := range []bool{false, true} {
		for _, tc := range []struct {
			name  string  // 需要验证的调度门。
			bound int64   // 为零表示首次继承主账号。
			rpm   int     // 主账号当前分钟请求数。
			cost  float64 // 主账号当前窗口费用。
			full  bool    // 主账号是否达到会话数上限。
			want  int64   // 最终选中的账号。
		}{
			{"inherited", 0, 9, 99, false, 1},
			{"sessions full", 0, 0, 0, true, 2},
			{"new task at base RPM", 0, 10, 0, false, 2},
			{"existing task in RPM reserve", 1, 10, 0, false, 1},
			{"RPM exhausted", 1, 12, 0, false, 2},
			{"new task at window limit", 0, 0, 100, false, 2},
			{"existing task in window reserve", 1, 0, 100, false, 1},
			{"window exhausted", 1, 0, 110, false, 2},
		} {
			t.Run(fmt.Sprintf("batch=%t/%s", batch, tc.name), func(t *testing.T) {
				cfg := testConfig()
				cfg.Gateway.Scheduling.LoadBatchEnabled = batch
				limits := &claudeSessionLimit{full: tc.full}
				svc := &GatewayService{cfg: cfg, accountRepo: repo, groupRepo: &mockGroupRepoForGateway{groups: map[int64]*Group{group.ID: group}},
					concurrencyService: NewConcurrencyService(&mockConcurrencyCache{}), cache: &mockGatewayCacheForPlatform{}, sessionLimitCache: limits}
				a := &ClaudeCodeAffinity{groupID: group.ID, child: true, preferredID: 1, boundID: tc.bound}
				ctx := a.SelectionContext(t.Context())
				ctx = context.WithValue(ctx, rpmPrefetchContextKey, map[int64]int{1: tc.rpm})
				ctx = context.WithValue(ctx, windowCostPrefetchContextKey, map[int64]float64{1: tc.cost})
				selected, err := svc.SelectAccountWithLoadAwareness(ctx, &group.ID, "metadata-sub", "claude-sonnet-4-5", nil, "", 7)
				require.NoError(t, err)
				require.True(t, selected.Acquired)
				defer selected.ReleaseFunc()
				require.Equal(t, tc.want, selected.Account.ID)
				if tc.full || tc.want == 1 {
					require.Equal(t, "metadata-sub", limits.registered)
				}
			})
		}
	}
}

// TestClaudeCodeBindingInvalid 区分可迁移的永久失效与暂时过滤或读失败，避免把临时分流写成主账号。
func TestClaudeCodeBindingInvalid(t *testing.T) {
	expired := time.Now().Add(-time.Hour)
	old := &Account{ID: 1, Status: StatusActive, Schedulable: true, GroupIDs: []int64{9}, ExpiresAt: &expired, AutoPauseOnExpired: true}
	repo := &gatewayProfitAccountRepo{account: old}
	s := &GatewayService{accountRepo: repo, cfg: testConfig()}
	a := &ClaudeCodeAffinity{boundID: 1, groupID: 9}
	// 只允许确切失效触发迁移，账号读取超时不能视为删除。
	check := func(want bool, wantErr error) {
		t.Helper()
		invalid, err := s.claudeBindingInvalid(t.Context(), a)
		require.ErrorIs(t, err, wantErr)
		require.Equal(t, want, invalid)
	}
	check(true, nil)
	old.AutoPauseOnExpired = false
	check(false, nil)
	old.GroupIDs = []int64{10}
	check(true, nil)
	repo.account, repo.err = nil, ErrAccountNotFound
	check(true, nil)
	repo.err = context.DeadlineExceeded
	check(false, context.DeadlineExceeded)
}
