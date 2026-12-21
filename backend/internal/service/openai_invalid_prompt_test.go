package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

const promptFlagReason = "Your prompt was flagged as potentially violating our usage policy. Please try again with a different prompt."

// 只有同一个错误对象既含 invalid_prompt 又明确说明使用政策拒绝时才命中。
func TestInvalidPromptRejectionRequiresPolicyReason(t *testing.T) {
	const rejection = `{"code":"invalid_prompt","message":"Invalid prompt: ` + promptFlagReason + `"}`
	c, _ := newCyberBlockTestCtx(nil, "{}")
	for _, payload := range []string{
		`{"error":` + rejection + `}`,
		`{"type":"response.failed","response":{"error":` + rejection + `}}`,
		`{"type":"error","code":"INVALID_PROMPT","message":"` + promptFlagReason + `"}`,
	} {
		markOpenAIInvalidPrompt(c, []byte(payload))
		markOpenAIInvalidPrompt(c, []byte(payload))
		require.Contains(t, TakeInvalidPromptRejection(c), promptFlagReason)
		require.Empty(t, TakeInvalidPromptRejection(c))
		require.False(t, openAIStreamErrorEventShouldFailover([]byte(payload), promptFlagReason))
		require.Nil(t, GetOpsCyberPolicy(c))
	}
	for _, payload := range []string{
		"", `{"error":{"code":"invalid_prompt","message":"Invalid prompt: missing input"}}`,
		`{"error":{"code":"cyber_policy","message":"` + promptFlagReason + `"}}`,
		`{"error":{"message":"` + promptFlagReason + `"}}`,
		`{"error":{"code":"invalid_prompt"},"response":{"error":{"message":"` + promptFlagReason + `"}}}`,
		`{"error":{"code":"invalid_prompt","message":"Invalid parameter: ` + promptFlagReason + `"}}`,
		`{"input":` + rejection + `}`,
	} {
		markOpenAIInvalidPrompt(c, []byte(payload))
		require.Empty(t, TakeInvalidPromptRejection(c), payload)
	}
}

// 旧配置只留证；打开计数后仍由现有自动封号开关、时间窗口及阈值决定是否封号。
func TestInvalidPromptModerationBanRules(t *testing.T) {
	userID := int64(7)
	for _, tc := range []struct {
		name      string // 审核策略组合。
		cfg       string // 已存储的审核配置。
		wantCount int    // 当次违规累计数。
		banned    bool   // 是否达到封号条件。
	}{
		{"default", `{"ban_threshold":1}`, 0, false},
		{"observe", `{"invalid_prompt_exclude_from_ban_count":false,"auto_ban_enabled":false,"ban_threshold":1}`, 3, false},
		{"ban", `{"invalid_prompt_exclude_from_ban_count":false,"cyber_policy_exclude_from_ban_count":true,"auto_ban_enabled":true,"ban_threshold":2,"violation_window_hours":24}`, 2, true},
		{"below threshold", `{"invalid_prompt_exclude_from_ban_count":false,"auto_ban_enabled":true,"ban_threshold":4}`, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			logs := &contentModerationTestRepo{logs: []ContentModerationLog{
				{UserID: &userID, Flagged: true, Action: ContentModerationActionCyberPolicy, CreatedAt: now},
				{UserID: &userID, Flagged: true, Action: ContentModerationActionInvalidPrompt, CreatedAt: now},
				{UserID: &userID, Flagged: true, Action: ContentModerationActionInvalidPrompt, CreatedAt: now.Add(-365 * 24 * time.Hour)},
				{UserID: &userID, Flagged: true, Mode: ContentModerationModeRiskControlLogOnly, Action: ContentModerationActionInvalidPrompt, CreatedAt: now},
			}}
			settings := &contentModerationTestSettingRepo{values: map[string]string{SettingKeyRiskControlEnabled: "true", SettingKeyContentModerationConfig: tc.cfg}}
			users := &contentModerationTestUserRepo{user: &User{ID: userID, Role: RoleUser, Status: StatusActive}}
			svc := NewContentModerationService(settings, logs, nil, nil, users, nil, nil, nil)
			t.Cleanup(svc.Stop)
			svc.RecordInvalidPromptEvent(context.Background(), ContentModerationCheckInput{UserID: userID, Model: "gpt-6.1-sol"}, promptFlagReason, false)
			last := requireContentModerationLogCount(t, logs, 5)[4]
			require.Equal(t, tc.wantCount, last.ViolationCount)
			require.Equal(t, tc.banned, last.AutoBanned)
			require.Equal(t, tc.banned, users.user.Status == StatusDisabled)
		})
	}
}

// 同一份提示词记录对后续其他类型命中的计数也使用当前开关。
func TestInvalidPromptExcludedFromOtherViolationCounts(t *testing.T) {
	userID := int64(17)
	logs := &contentModerationTestRepo{logs: []ContentModerationLog{
		{UserID: &userID, Flagged: true, Action: ContentModerationActionInvalidPrompt, CreatedAt: time.Now()},
	}}
	svc := &ContentModerationService{repo: logs}
	current := &ContentModerationLog{UserID: &userID, Flagged: true, Action: ContentModerationActionCyberPolicy}
	cfg := defaultContentModerationConfig()
	svc.applyFlaggedAccountSideEffects(context.Background(), cfg, current)
	require.Equal(t, 1, current.ViolationCount)
	cfg.InvalidPromptExcludeFromBanCount = false
	svc.applyFlaggedAccountSideEffects(context.Background(), cfg, current)
	require.Equal(t, 2, current.ViolationCount)
}

// 上游拒绝不依赖本地采样或 API 审核，但要遵守风控总开关、分组和模型范围。
func TestInvalidPromptModerationScope(t *testing.T) {
	const cfg = `{"enabled":false,"sample_rate":0,"all_groups":false,"group_ids":[7],"model_filter":{"type":"include","models":["gpt-6.1-sol"]}}`
	settings := &contentModerationTestSettingRepo{values: map[string]string{SettingKeyContentModerationConfig: cfg}}
	off := &ContentModerationService{settingRepo: settings, repo: &contentModerationTestRepo{}, asyncQueue: make(chan contentModerationTask, 4)}
	group := int64(7)
	input := ContentModerationCheckInput{UserID: 3, GroupID: &group, Model: "gpt-6.1-sol"}
	off.RecordInvalidPromptEvent(context.Background(), input, promptFlagReason, false)
	require.Empty(t, off.asyncQueue)
	settings.values[SettingKeyRiskControlEnabled] = "true"
	svc := &ContentModerationService{settingRepo: settings, repo: &contentModerationTestRepo{}, asyncQueue: make(chan contentModerationTask, 4)}
	svc.RecordInvalidPromptEvent(context.Background(), ContentModerationCheckInput{UserID: 3, Model: input.Model}, promptFlagReason, false)
	svc.RecordInvalidPromptEvent(context.Background(), ContentModerationCheckInput{UserID: 3, GroupID: &group, Model: "other"}, promptFlagReason, false)
	require.Empty(t, svc.asyncQueue)
	svc.RecordInvalidPromptEvent(context.Background(), input, promptFlagReason, true)
	require.Len(t, svc.asyncQueue, 1)
	require.Equal(t, ContentModerationModeRiskControlLogOnly, (<-svc.asyncQueue).log.Mode)
}

// 无显式会话时，仅相同来源和已有对话历史前缀可以命中提示词屏蔽，关闭后忽略残留键。
func TestInvalidPromptSessionBlockTranscript(t *testing.T) {
	ctx := context.Background()
	cache := &comboCacheAndStore{}
	settings := &fakeSettingRepo{vals: map[string]string{SettingKeyInvalidPromptSessionBlockEnabled: "true", SettingKeyInvalidPromptSessionBlockTTLSeconds: "75"}}
	gateway := &OpenAIGatewayService{cache: cache, settingService: NewSettingService(settings, nil)}
	enabled, ttl := gateway.InvalidPromptSessionBlockRuntime(ctx)
	require.True(t, enabled)
	require.Equal(t, 75*time.Second, ttl)
	const ip = "203.0.113.42"
	c, body := newCyberBlockTestCtx(nil, `{"messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"hi"},{"role":"user","content":"again"}]}`)
	blocks := CyberSessionTranscriptBlocks(7, body)
	require.NotEmpty(t, blocks)
	block := blocks[0]
	gateway.MarkInvalidPromptSessionBlocked(ctx, CyberSessionBlock{APIKeyID: 7, Keys: []string{block.Key}, TranscriptLengths: []int{block.Length}, ScopeKey: CyberSessionScopeKey(7, ip, "client")}, ttl)
	require.True(t, IsInvalidPromptSessionBlock(gateway.FindCyberSessionBlockedForRequest(ctx, 7, c, body, ip, "client")))
	// 另一个来源也存在同长度的有效记录时，仍须核对来源和精确历史。
	gateway.MarkInvalidPromptSessionBlocked(ctx, CyberSessionBlock{APIKeyID: 7, Keys: []string{"another"}, TranscriptLengths: []int{block.Length}, ScopeKey: CyberSessionScopeKey(7, "203.0.113.99", "client")}, ttl)
	require.Empty(t, gateway.FindCyberSessionBlockedForRequest(ctx, 7, c, body, "203.0.113.99", "client"))
	require.Empty(t, gateway.FindCyberSessionBlockedForRequest(ctx, 8, c, body, ip, "client"))
	gateway.settingService = NewSettingService(&fakeSettingRepo{vals: map[string]string{SettingKeyCyberSessionBlockEnabled: "true"}}, nil)
	require.Empty(t, gateway.FindCyberSessionBlockedForRequest(ctx, 7, c, body, ip, "client"))
}

// 官方流的裸 error 可能被成功终态纠正，HTTP 和 WS 桥接均不能再据此屏蔽或封号。
func TestInvalidPromptRecoveredStreamClearsRejection(t *testing.T) {
	const stream = `data: {"type":"error","error":{"code":"invalid_prompt","message":"` + promptFlagReason + `"}}

data: {"type":"response.completed","response":{"id":"resp_ok","status":"completed","output":[],"usage":{"input_tokens":7,"output_tokens":3}}}

`
	account := &Account{ID: 9, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 1}
	for _, ws := range []bool{false, true} {
		c, payload := newCyberBlockTestCtx(nil, `{"type":"response.create","model":"gpt-5","input":"hello"}`)
		resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(stream))}
		svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: &httpUpstreamRecorder{resp: resp}, toolCorrector: NewCodexToolCorrector()}
		if ws {
			result, err := svc.proxyOpenAIWSHTTPBridgeTurn(context.Background(), c, account, "test-token", payload, len(payload), "gpt-5", "", "", "", "", 2, nil, func([]byte) error { return nil })
			require.NoError(t, err)
			require.Equal(t, "response.completed", result.UpstreamTerminalEvent)
		} else {
			result, err := svc.handleStreamingResponse(context.Background(), resp, c, account, time.Now(), "gpt-5", "gpt-5")
			require.NoError(t, err)
			require.Equal(t, 7, result.usage.InputTokens)
		}
		require.Empty(t, TakeInvalidPromptRejection(c))
	}
}
