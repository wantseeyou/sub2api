package repository

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// TestGroupRepositoryCodexCLIOnly 验证真实存储的默认值、开关更新和精简鉴权查询均保留分组策略。
func TestGroupRepositoryCodexCLIOnly(t *testing.T) {
	keyRepo, client := newAPIKeyRepoSQLite(t)
	ctx := context.Background()
	repo := newGroupRepositoryWithSQL(client, keyRepo.sql)
	group := &service.Group{
		Name: "codex-cli-desktop", Platform: service.PlatformOpenAI, Status: service.StatusActive,
		SubscriptionType: service.SubscriptionTypeStandard, RateMultiplier: 1, ImageRateMultiplier: 1,
		VideoRateMultiplier: 1, BatchImageDiscountMultiplier: 0.5, BatchImageHoldMultiplier: 0.6, PeakRateMultiplier: 1,
	}
	require.NoError(t, repo.Create(ctx, group))
	stored, err := repo.GetByIDLite(ctx, group.ID)
	require.NoError(t, err)
	require.False(t, stored.CodexCLIOnly)
	stored.CodexCLIOnly = true
	stored.CodexClientPolicy = service.GroupCodexClientPolicy{Mode: "inherit", MinCLIVersion: "0.178.0", MinDesktopVersion: "26.1223.1", AllowAppServerClients: true}
	require.NoError(t, repo.Update(ctx, stored))
	user := mustCreateAPIKeyRepoUser(t, ctx, client, "codex-group-policy@test.invalid")
	key := &service.APIKey{UserID: user.ID, Key: "test-codex-group-policy", Name: "test", GroupID: &group.ID, Status: service.StatusActive}
	require.NoError(t, keyRepo.Create(ctx, key))
	authKey, err := keyRepo.GetByKeyForAuth(ctx, key.Key)
	require.NoError(t, err)
	require.NotNil(t, authKey.Group)
	require.True(t, authKey.Group.CodexCLIOnly)
	require.Equal(t, stored.CodexClientPolicy, authKey.Group.CodexClientPolicy)

	recreatedRepo := newGroupRepositoryWithSQL(client, keyRepo.sql)
	reloaded, err := recreatedRepo.GetByIDLite(ctx, group.ID)
	require.NoError(t, err)
	require.True(t, reloaded.CodexCLIOnly)
	require.Equal(t, stored.CodexClientPolicy, reloaded.CodexClientPolicy)
	reloaded.CodexCLIOnly = false
	require.NoError(t, recreatedRepo.Update(ctx, reloaded))
	authKey, err = keyRepo.GetByKeyForAuth(ctx, key.Key)
	require.NoError(t, err)
	require.False(t, authKey.Group.CodexCLIOnly)
}

// TestCodexGroupPolicyIndependentOfSharedAccountCredentials 验证 OAuth/API Key 账号跨分组共用时，鉴权仍分别读取各组策略。
func TestCodexGroupPolicyIndependentOfSharedAccountCredentials(t *testing.T) {
	for _, accountType := range []string{service.AccountTypeOAuth, service.AccountTypeAPIKey} {
		t.Run(accountType, func(t *testing.T) {
			keyRepo, client := newAPIKeyRepoSQLite(t)
			ctx := context.Background()
			account, err := client.Account.Create().SetName("shared-account").SetPlatform(service.PlatformOpenAI).
				SetType(accountType).SetCredentials(map[string]any{"test": "not-a-real-credential"}).Save(ctx)
			require.NoError(t, err)
			policy := service.GroupCodexClientPolicy{MinCLIVersion: "0.178.0", MinDesktopVersion: "26.1223.1", AllowAppServerClients: true}
			restricted, err := client.Group.Create().SetName("restricted").SetCodexCliOnly(true).SetCodexClientPolicy(policy).Save(ctx)
			require.NoError(t, err)
			open, err := client.Group.Create().SetName("open").Save(ctx)
			require.NoError(t, err)
			_, err = client.AccountGroup.CreateBulk(
				client.AccountGroup.Create().SetAccountID(account.ID).SetGroupID(restricted.ID),
				client.AccountGroup.Create().SetAccountID(account.ID).SetGroupID(open.ID),
			).Save(ctx)
			require.NoError(t, err)
			user := mustCreateAPIKeyRepoUser(t, ctx, client, "shared-codex-policy@test.invalid")
			restrictedKey := &service.APIKey{UserID: user.ID, Key: "test-restricted", Name: "restricted", GroupID: &restricted.ID, Status: service.StatusActive}
			openKey := &service.APIKey{UserID: user.ID, Key: "test-open", Name: "open", GroupID: &open.ID, Status: service.StatusActive}
			require.NoError(t, keyRepo.Create(ctx, restrictedKey))
			require.NoError(t, keyRepo.Create(ctx, openKey))
			loadedRestricted, err := keyRepo.GetByKeyForAuth(ctx, restrictedKey.Key)
			require.NoError(t, err)
			loadedOpen, err := keyRepo.GetByKeyForAuth(ctx, openKey.Key)
			require.NoError(t, err)
			require.True(t, loadedRestricted.Group.CodexCLIOnly)
			require.Equal(t, policy, loadedRestricted.Group.CodexClientPolicy)
			require.False(t, loadedOpen.Group.CodexCLIOnly)
			require.Equal(t, service.GroupCodexClientPolicy{}, loadedOpen.Group.CodexClientPolicy)
		})
	}
}
