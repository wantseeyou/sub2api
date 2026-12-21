//go:build unit

package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/internal/testutil"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const promptPolicyError = `{"type":"invalid_request_error","code":"invalid_prompt","message":"Invalid prompt: your prompt was flagged as potentially violating our usage policy. Please try again with a different prompt: https://platform.openai.com/docs/guides/reasoning#advice-on-prompting"}`
const promptPolicyFailed = `{"type":"response.failed","response":{"id":"resp_test","model":"gpt-6.1-sol","status":"failed","error":` + promptPolicyError + `}}`

// 使用真实审核队列与 Redis 缓存，验证不同上游响应在网关出口的记录和下一次请求的准入。
func newInvalidPromptHandler(t *testing.T, upstream service.HTTPUpstream, passthrough bool, settings map[string]string) (*OpenAIGatewayHandler, *contentModerationHandlerTestRepo) {
	t.Helper()
	repo := &contentModerationHandlerSettingRepo{values: settings}
	cfg := &config.Config{RunMode: config.RunModeSimple}
	accounts := openAIImagesFailoverAccountRepo{accounts: []service.Account{{
		ID: 1, Name: "prompt-test", Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
		Status: service.StatusActive, Schedulable: true, Concurrency: 1,
		Credentials: map[string]any{
			"api_key": "test-key",
			// 提示词拒绝优先于池模式的 400 同账号重试。
			"pool_mode": true, "pool_mode_retry_status_codes": []any{float64(http.StatusBadRequest)},
		},
		Extra: map[string]any{"openai_passthrough": passthrough},
	}}}
	gateway := service.NewOpenAIGatewayService(accounts, nil, nil, nil, nil, nil, testutil.NewRedisGatewayCache(t), cfg,
		nil, nil, nil, nil, nil, upstream, nil, nil, nil, nil, nil, nil, service.NewSettingService(repo, nil), nil)
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	logs := &contentModerationHandlerTestRepo{}
	moderation := service.NewContentModerationService(repo, logs, nil, nil, nil, nil, nil, nil)
	t.Cleanup(moderation.Stop)
	h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
	h.contentModerationService = moderation
	return h, logs
}

// 复现流式失败和 HTTP 400；同一轮的多个错误帧只能计一次，后续本地屏蔽不增加计数。
func TestInvalidPromptResponsesAuditAndBlock(t *testing.T) {
	const failureSSE = "data: " + promptPolicyFailed + "\n\n"
	const repeatedSSE = "data: {\"type\":\"error\",\"error\":" + promptPolicyError + "}\n\n" + failureSSE
	const partialSSE = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n" + failureSSE
	const failureHTTP = `{"error":` + promptPolicyError + `}`
	for _, tc := range []struct {
		name        string // 上游响应场景。
		passthrough bool   // 选择透传或原生响应处理。
		payload     string // 上游原始响应体。
	}{
		{"SSE", false, failureSSE},
		{"SSE after output", false, partialSSE},
		{"SSE passthrough", true, failureSSE},
		{"duplicate frames", true, repeatedSSE},
		{"HTTP", false, failureHTTP},
		{"HTTP passthrough", true, failureHTTP},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, contentType := http.StatusOK, "text/event-stream"
			if tc.payload == failureHTTP {
				status, contentType = http.StatusBadRequest, "application/json"
			}
			upstream := &openAIPassthroughKeepaliveUpstream{responses: []*http.Response{{
				StatusCode: status, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(tc.payload)),
			}}}
			h, repo := newInvalidPromptHandler(t, upstream, tc.passthrough, map[string]string{
				service.SettingKeyRiskControlEnabled:                  "true",
				service.SettingKeyContentModerationConfig:             `{"enabled":true,"mode":"pre_block","keyword_blocking_mode":"keyword_only","invalid_prompt_exclude_from_ban_count":false,"auto_ban_enabled":false,"email_on_hit":false}`,
				service.SettingKeyInvalidPromptSessionBlockEnabled:    "true",
				service.SettingKeyInvalidPromptSessionBlockTTLSeconds: "90",
			})
			c, w, _ := newOpenAIPassthroughKeepaliveContext(t)
			c.Request.Header.Set("session_id", "one")
			c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkey.RequestID, "req-prompt"))
			h.Responses(c)
			if tc.passthrough && status == http.StatusBadRequest {
				// 默认透传错误脱敏不能导致丢失内部证据。
				require.Equal(t, http.StatusBadRequest, w.Code)
				require.Equal(t, "upstream_error", gjson.Get(w.Body.String(), "error.type").String())
			} else {
				require.Contains(t, w.Body.String(), "flagged as potentially violating")
			}
			require.Nil(t, service.GetOpsCyberPolicy(c))
			require.Nil(t, service.GetOpsOpenAISafety(c), "同一次拒绝不能再登记为通用安全事件")
			require.Eventually(t, func() bool { return len(repo.logSnapshot()) == 1 }, 2*time.Second, 5*time.Millisecond)
			log := repo.logSnapshot()[0]
			require.Equal(t, "req-prompt", log.RequestID)
			require.Equal(t, service.ContentModerationActionInvalidPrompt, log.Action)
			require.Equal(t, 1, log.ViolationCount)
			require.True(t, log.Flagged)
			require.False(t, log.AutoBanned)
			require.Equal(t, int64(100), *log.UserID)
			require.Contains(t, log.Error, "usage policy")
			require.Empty(t, log.InputExcerpt)
			same, local, _ := newOpenAIPassthroughKeepaliveContext(t)
			same.Request.Header.Set("session_id", "one")
			h.Responses(same)
			require.Equal(t, http.StatusForbidden, local.Code, local.Body.String())
			require.Equal(t, "session_blocked_by_invalid_prompt", gjson.Get(local.Body.String(), "error.code").String())
			require.Equal(t, []int64{1}, upstream.callIDs())
			require.Len(t, repo.logSnapshot(), 1)
			other, _, _ := newOpenAIPassthroughKeepaliveContext(t)
			other.Request.Header.Set("session_id", "two")
			key, _ := middleware.GetAPIKeyFromContext(other)
			require.Empty(t, h.findBlockedCyberSessionForAPIKey(other, key, []byte(`{"input":"hello"}`)))
		})
	}
}

// 只观察时仍留证；白名单即使开启计次和屏蔽也不会受到本地处罚。
func TestInvalidPromptObserveAndAllowlist(t *testing.T) {
	for _, trusted := range []bool{false, true} {
		settings := map[string]string{service.SettingKeyRiskControlEnabled: "true"}
		if trusted {
			settings[service.SettingKeyCyberPolicyUserAllowlist] = "100"
			settings[service.SettingKeyInvalidPromptSessionBlockEnabled] = "true"
			settings[service.SettingKeyContentModerationConfig] = `{"invalid_prompt_exclude_from_ban_count":false}`
		}
		h, repo := newInvalidPromptHandler(t, &openAIPassthroughKeepaliveUpstream{responses: []*http.Response{{
			StatusCode: http.StatusBadRequest, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"error":` + promptPolicyError + `}`)),
		}}}, true, settings)
		c, _, _ := newOpenAIPassthroughKeepaliveContext(t)
		c.Request.Header.Set("session_id", "observe")
		key, _ := middleware.GetAPIKeyFromContext(c)
		key.UserID = 100
		h.Responses(c)
		require.Eventually(t, func() bool { return len(repo.logSnapshot()) == 1 }, 2*time.Second, 5*time.Millisecond)
		log := repo.logSnapshot()[0]
		require.Zero(t, log.ViolationCount)
		require.False(t, log.AutoBanned)
		if trusted {
			require.Equal(t, service.ContentModerationModeRiskControlLogOnly, log.Mode)
		}
		require.Empty(t, h.gatewayService.FindCyberSessionBlockedForRequest(c.Request.Context(), key.ID, c, nil, "", ""))
	}
}

// 当前或其他连接触发屏蔽后，已建立的 WS 都必须在下一轮写入上游之前拒绝。
func TestInvalidPromptWebSocketBlock(t *testing.T) {
	t.Run("same connection", func(t *testing.T) { checkInvalidPromptWebSocket(t, false) })
	t.Run("another connection", func(t *testing.T) { checkInvalidPromptWebSocket(t, true) })
}

// 复用一次真实握手，区分连接内标记与共享会话缓存的拦截效果。
func checkInvalidPromptWebSocket(t *testing.T, external bool) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	firstEvent := promptPolicyFailed
	if external {
		firstEvent = `{"type":"response.completed","response":{"id":"resp_ok","model":"gpt-5.1","status":"completed","usage":{"input_tokens":1,"output_tokens":1}}}`
	}
	secondFrame := make(chan bool, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := coderws.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
		defer cancel()
		if _, _, err = conn.Read(ctx); err != nil {
			t.Error(err)
			return
		}
		if err = conn.Write(ctx, coderws.MessageText, []byte(firstEvent)); err != nil {
			t.Error(err)
			return
		}
		_, _, err = conn.Read(ctx)
		secondFrame <- err == nil
	}))
	t.Cleanup(upstream.Close)
	harness := newOpenAIWSPassthroughHandlerHarness(t, upstream.URL, map[string]string{
		service.SettingKeyInvalidPromptSessionBlockEnabled: "true",
		service.SettingKeyCyberSessionBlockEnabled:         "false",
	})
	t.Cleanup(harness.handler.contentModerationService.Stop)
	t.Cleanup(harness.handler.billingCacheService.Stop)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	request := []byte(`{"type":"response.create","model":"gpt-5.1","prompt_cache_key":"ws-test","input":"test"}`)
	require.NoError(t, harness.clientConn.Write(ctx, coderws.MessageText, request))
	_, event, err := harness.clientConn.Read(ctx)
	require.NoError(t, err)
	if external {
		require.Equal(t, "response.completed", gjson.GetBytes(event, "type").String())
		keyCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
		keyCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		key := service.CyberSessionExplicitBlockKey(harness.apiKey.ID, keyCtx, request)
		require.NotEmpty(t, key)
		harness.handler.gatewayService.MarkInvalidPromptSessionBlocked(ctx, service.CyberSessionBlock{APIKeyID: harness.apiKey.ID, Keys: []string{key}}, time.Minute)
	} else {
		require.Equal(t, "response.failed", gjson.GetBytes(event, "type").String())
		require.Eventually(t, func() bool { return len(harness.moderationRepo.logSnapshot()) == 1 }, 2*time.Second, 5*time.Millisecond)
	}
	// 后续帧省略 prompt_cache_key 时，沿用连接首帧的会话。
	require.NoError(t, harness.clientConn.Write(ctx, coderws.MessageText, []byte(`{"type":"response.create","model":"gpt-5.1","input":"follow-up"}`)))
	_, _, err = harness.clientConn.Read(ctx)
	require.Equal(t, coderws.StatusPolicyViolation, coderws.CloseStatus(err))
	require.Contains(t, err.Error(), "提示词安全策略")
	select {
	case forwarded := <-secondFrame:
		require.False(t, forwarded)
	case <-ctx.Done():
		t.Fatal("upstream connection was not closed")
	}
	logs := harness.moderationRepo.logSnapshot()
	if external {
		require.Empty(t, logs)
		return
	}
	require.Len(t, logs, 1)
	require.Equal(t, service.ContentModerationActionInvalidPrompt, logs[0].Action)
	require.Zero(t, logs[0].ViolationCount)
}
