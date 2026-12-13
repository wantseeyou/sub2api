//go:build unit

package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// TestGPT63PersistentForkCompatibility 验证映射后的持久推理不被默认 high 覆盖，分组降档和拒绝仍生效。
func TestGPT63PersistentForkCompatibility(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, policy := range []struct {
			name   string // 分组策略场景。
			max    string // 允许的固定推理上限，空值表示不限制。
			action string // 超过上限时降档或拒绝。
		}{
			{"unbounded", "", ReasoningEffortOverLimitDeny},
			{"downgrade", "high", ReasoningEffortOverLimitDowngrade},
			{"deny", "high", ReasoningEffortOverLimitDeny},
		} {
			name := policy.name
			if passthrough {
				name += "/passthrough"
			}
			t.Run(name, func(t *testing.T) {
				account := rawChatCompletionsTestAccount()
				account.Credentials["model_mapping"] = map[string]any{"public": "gpt-6.3-astra-2026-12-11"}
				account.Extra = map[string]any{"openai_passthrough": passthrough}
				body := []byte("{\"model\":\"public\",\"input\":\"hi\",\"reasoning\":{\"experimental\":{\"persistent\":{\"deadline\":\"24h\"}}}}")
				ctx := context.WithValue(context.Background(), ctxkey.Group, &Group{
					ID: 1, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true,
					MaxReasoningEffort: policy.max, MaxReasoningEffortOverLimit: policy.action,
				})
				capture := &httpUpstreamRecorder{err: errors.New("stop after capturing outbound request")}
				svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: capture}
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(string(body))).WithContext(ctx)
				_, err := svc.Forward(ctx, c, account, body)
				if policy.max != "" && policy.action == ReasoningEffortOverLimitDeny {
					require.True(t, IsReasoningEffortPolicyDenied(err))
					require.Empty(t, capture.requests)
					return
				}
				require.NotNil(t, capture.lastReq)
				if policy.max == "" {
					require.False(t, gjson.GetBytes(capture.lastBody, "reasoning.effort").Exists())
					require.Equal(t, "24h", gjson.GetBytes(capture.lastBody, "reasoning.experimental.persistent.deadline").String())
				} else {
					require.Equal(t, "high", gjson.GetBytes(capture.lastBody, "reasoning.effort").String())
					require.False(t, gjson.GetBytes(capture.lastBody, "reasoning.experimental.persistent").Exists())
				}
			})
		}
	}
}

// TestRoleTierEndpointPatch 验证角色的无关扩展补丁不能把旧端点的计费授权带到新端点。
func TestRoleTierEndpointPatch(t *testing.T) {
	for _, tc := range []struct {
		name     string         // 地址和显式选项组合。
		endpoint string         // 本次保存的目标地址。
		extra    map[string]any // 原始扩展配置补丁。
		role     bool           // 是否使用角色的增量合并语义。
		want     bool           // 保存后是否保留计费覆盖选项。
	}{
		{"role relay changed", "https://new.example/v1", map[string]any{"openai_passthrough": true}, true, false},
		{"role official changed", "https://api.openai.com", map[string]any{"openai_passthrough": true}, true, false},
		{"role explicit opt in", "https://new.example/v1", map[string]any{OpenAIIgnoreDefaultServiceTierDowngradeExtraKey: true}, true, true},
		{"role explicit opt out", "https://new.example/v1", map[string]any{OpenAIIgnoreDefaultServiceTierDowngradeExtraKey: false}, true, false},
		{"role same endpoint", "https://old.example/v1", map[string]any{"openai_passthrough": true}, true, true},
		{"admin explicit opt in", "https://new.example/v1", map[string]any{OpenAIIgnoreDefaultServiceTierDowngradeExtraKey: true}, false, true},
		{"admin credentials only", "https://new.example/v1", nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &serviceTierExtraRepoStub{account: &Account{
				ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
				Credentials: map[string]any{"api_key": "test", "base_url": "https://old.example/v1"},
				Extra:       map[string]any{OpenAIIgnoreDefaultServiceTierDowngradeExtraKey: true},
			}}
			ctx := context.Background()
			if tc.role {
				ctx = adminaccess.WithRole(ctx, &adminaccess.RoleAccess{Permissions: []string{"accounts.configuration", "accounts.network"}})
			}
			svc := &adminServiceImpl{accountRepo: repo}
			updated, err := svc.UpdateAccount(ctx, 1, &UpdateAccountInput{
				Credentials: map[string]any{"base_url": tc.endpoint}, Extra: tc.extra,
			})
			require.NoError(t, err)
			require.Equal(t, tc.want, updated.IsOpenAIIgnoreDefaultServiceTierDowngradeEnabled())
		})
	}
}

// TestRoleVideoReadBridgeInherit 验证切回继承时不会重新启用旧配置，且不会删除其他设置。
func TestRoleVideoReadBridgeInherit(t *testing.T) {
	repo := &serviceTierExtraRepoStub{account: &Account{
		ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Extra: map[string]any{
			CodexVideoReadBridgeExtraKey:       false,
			CodexVideoReadBridgeLegacyExtraKey: true,
			"openai":                           map[string]any{CodexVideoReadBridgeExtraKey: true, "keep": "value"},
		},
	}}
	ctx := adminaccess.WithRole(context.Background(), &adminaccess.RoleAccess{Permissions: []string{"accounts.configuration"}})
	svc := &adminServiceImpl{accountRepo: repo}
	updated, err := svc.UpdateAccount(ctx, 1, &UpdateAccountInput{Extra: map[string]any{CodexVideoReadBridgeExtraKey: nil}})
	require.NoError(t, err)
	require.Nil(t, updated.CodexVideoReadBridgeOverride())
	require.Equal(t, map[string]any{"keep": "value"}, updated.Extra["openai"])
}

// autoResetConfigChangeRepo 在最后一次账号复核时应用配置变更，稳定复现查询后的窗口切换。
type autoResetConfigChangeRepo struct {
	*autoResetTestAccountRepo                // 复用线程安全的账号快照仓库。
	reads                     int            // 本次核销流程已读取账号的次数。
	changes                   map[string]any // 第三次读取前写入的窗口或阈值配置。
}

// GetByID 在核销前的最后一次读取返回更新后的配置，其他调用保持原夹具行为。
func (r *autoResetConfigChangeRepo) GetByID(ctx context.Context, id int64) (*Account, error) {
	r.reads++
	if r.reads == 3 {
		r.mu.Lock()
		for key, value := range r.changes {
			r.account.Extra[key] = value
		}
		r.mu.Unlock()
	}
	return r.autoResetTestAccountRepo.GetByID(ctx, id)
}

// TestAutoResetFinalConfig 验证最后一次读取后按最新窗口和阈值决定核销，并记录实际触发窗口。
func TestAutoResetFinalConfig(t *testing.T) {
	for _, tc := range []struct {
		name       string         // 核销前配置变化场景。
		changes    map[string]any // 最后一次读取时生效的配置。
		both       bool           // 是否让两个窗口均达到原用卡阈值。
		wantCalls  int32          // 允许的核销次数。
		wantWindow string         // 最终核销对应的窗口。
	}{
		{"disable reached window", map[string]any{OpenAIAutoResetCredit7dDisabledExtraKey: true}, false, 0, ""},
		{"raise reached threshold", map[string]any{OpenAIAutoResetCredit7dThresholdExtraKey: 1.0}, false, 0, ""},
		{"switch to remaining window", map[string]any{OpenAIAutoResetCredit7dDisabledExtraKey: true}, true, 1, "5h"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, baseRepo, quota := newResetThresholdTestFixture(t, nil, 1)
			quota.usage.autoResetCandidates = []openAIAutoResetCreditCandidate{{ID: "test-credit", ExpiresAt: time.Now().Add(72 * time.Hour).UTC().Format(time.RFC3339)}}
			if tc.both {
				baseRepo.setExtraForTest("codex_5h_used_percent", 99.0)
				baseRepo.setExtraForTest("codex_5h_reset_at", time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
				quota.usage.RateLimit.PrimaryWindow = &OpenAIRateLimitWindow{UsedPercent: 99, LimitWindowSeconds: 5 * 3600, ResetAfterSeconds: 3600, ResetAt: time.Now().Add(time.Hour).Unix()}
			}
			repo := &autoResetConfigChangeRepo{autoResetTestAccountRepo: baseRepo, changes: tc.changes}
			svc.accountRepo = repo
			require.NoError(t, svc.evaluateAccount(context.Background(), baseRepo.account.ID))
			require.GreaterOrEqual(t, repo.reads, 3)
			require.Equal(t, tc.wantCalls, quota.resetCalls.Load())
			if tc.wantCalls > 0 {
				require.Equal(t, tc.wantWindow, baseRepo.stateForTest().TriggerWindow)
			}
		})
	}
}

// TestGPT63PersistentWebSocketForkCompatibility 验证透传首帧和后续帧同时保留持久推理、模型映射及 GPT 身份。
func TestGPT63PersistentWebSocketForkCompatibility(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(context.Canceled)
	upstream := newStagedPassthroughConn()
	svc := newPassthroughLifecycleService(passthroughLifecycleConfig(), upstream)
	account := passthroughLifecycleAccount()
	account.Credentials["model_mapping"] = map[string]any{"public": "gpt-6.3-astra-2026-12-11"}
	server, serverErr := startPassthroughLifecycleServer(t, ctx, svc, account)
	defer server.Close()
	client, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	defer func() { _ = client.CloseNow() }()
	frame := []byte("{\"type\":\"response.create\",\"model\":\"public\",\"instructions\":\"You are Codex, an agent based on GPT-5.\",\"input\":[],\"reasoning\":{\"experimental\":{\"persistent\":{\"deadline\":\"24h\"}}}}")
	for turn := 0; turn < 2; turn++ {
		require.NoError(t, client.Write(ctx, coderws.MessageText, frame))
		outbound := requirePassthroughUpstreamWrite(t, upstream, 3*time.Second)
		require.Equal(t, "gpt-6.3-astra-2026-12-11", gjson.GetBytes(outbound, "model").String())
		require.False(t, gjson.GetBytes(outbound, "reasoning.effort").Exists())
		require.Equal(t, "24h", gjson.GetBytes(outbound, "reasoning.experimental.persistent.deadline").String())
		require.Contains(t, gjson.GetBytes(outbound, "instructions").String(), "You are Codex")
		upstream.Send("{\"type\":\"response.completed\",\"response\":{\"id\":\"resp_persistent\",\"model\":\"gpt-6.3-astra-2026-12-11\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}")
		_, err = readPassthroughLifecycleFrame(t, client, 3*time.Second)
		require.NoError(t, err)
	}
	_ = client.CloseNow()
	cancel(context.Canceled)
	select {
	case <-serverErr:
	case <-time.After(3 * time.Second):
		t.Fatal("persistent websocket did not stop after client disconnect")
	}
}
