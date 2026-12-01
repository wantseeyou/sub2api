//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// compositeUpgradeAuthSpy 记录分组平台变更后的鉴权缓存失效，其他接口由内嵌契约占位。
type compositeUpgradeAuthSpy struct {
	APIKeyAuthCacheInvalidator         // 未涉及的鉴权失效接口。
	groupIDs                   []int64 // 本次操作失效的分组 ID。
}

// InvalidateAuthCacheByGroupID 记录需重新加载分组平台的现有 Key。
func (s *compositeUpgradeAuthSpy) InvalidateAuthCacheByGroupID(_ context.Context, id int64) {
	s.groupIDs = append(s.groupIDs, id)
}

// TestUpgradeGroupToCompositePreservesKeyIdentity 验证升级复用原分组，不访问 Key 或账号绑定写接口。
func TestUpgradeGroupToCompositePreservesKeyIdentity(t *testing.T) {
	for _, platform := range []string{PlatformOpenAI, PlatformAnthropic, PlatformGemini, PlatformGrok, PlatformAntigravity} {
		t.Run(platform, func(t *testing.T) {
			daily := 10.0
			repo := &groupPlatformRepoStub{group: &Group{
				ID: 42, Name: "existing", Platform: platform, RateMultiplier: 1.5,
				DailyLimitUSD: &daily, ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"gpt-5", "gemini-4-carbon-high"}},
			}}
			auth := &compositeUpgradeAuthSpy{}
			channel := &channelCacheInvalidatorSpy{}
			svc := &adminServiceImpl{groupRepo: repo, authCacheInvalidator: auth, channelCacheInvalidator: channel}
			got, err := svc.UpdateGroup(context.Background(), 42, &UpdateGroupInput{Platform: PlatformComposite})
			require.NoError(t, err)
			require.Equal(t, int64(42), got.ID)
			require.Equal(t, PlatformComposite, got.Platform)
			require.Equal(t, 1.5, got.RateMultiplier)
			require.Equal(t, &daily, got.DailyLimitUSD)
			require.Equal(t, repo.group.ModelAllowlist, got.ModelAllowlist)
			require.Equal(t, []int64{42}, auth.groupIDs)
			require.Equal(t, 1, channel.calls)
			// 未注入 Key 和账号写入依赖：若升级试图重建 Key 或替换绑定，该用例会直接失败。
		})
	}
}
