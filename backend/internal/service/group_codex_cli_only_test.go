//go:build unit

package service

import (
	"context"
	"encoding/json"
	"testing"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/stretchr/testify/require"
)

// TestAdminGroupCodexCLIOnlyCreate 验证新分组默认不限制，显式开启后持久化准入策略。
func TestAdminGroupCodexCLIOnlyCreate(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		repo := &groupRepoStubForAdmin{}
		svc := &adminServiceImpl{groupRepo: repo}
		created, err := svc.CreateGroup(context.Background(), &CreateGroupInput{
			Name: "codex-clients", Platform: PlatformOpenAI, RateMultiplier: 1, CodexCLIOnly: enabled,
			CodexClientPolicy: GroupCodexClientPolicy{MinCLIVersion: "0.178.0", MinDesktopVersion: "26.1223.1", AllowAppServerClients: true},
		})
		require.NoError(t, err)
		require.Equal(t, enabled, created.CodexCLIOnly)
		require.Equal(t, enabled, repo.created.CodexCLIOnly)
		require.Equal(t, "0.178.0", repo.created.CodexClientPolicy.MinCLIVersion)
		require.Equal(t, "26.1223.1", repo.created.CodexClientPolicy.MinDesktopVersion)
	}
}

// TestAdminGroupCodexCLIOnlyUpdate 验证部分更新语义、显式关闭和认证缓存失效。
func TestAdminGroupCodexCLIOnlyUpdate(t *testing.T) {
	truth, falsity := true, false
	for _, requested := range []*bool{nil, &truth, &falsity} {
		existing := &Group{ID: 42, Name: "codex-clients", Platform: PlatformOpenAI, Status: StatusActive, CodexCLIOnly: true}
		repo := &groupRepoStubForAdmin{getByID: existing}
		invalidator := &authCacheInvalidatorStub{}
		svc := &adminServiceImpl{groupRepo: repo, authCacheInvalidator: invalidator}
		updated, err := svc.UpdateGroup(context.Background(), existing.ID, &UpdateGroupInput{CodexCLIOnly: requested})
		require.NoError(t, err)
		want := requested == nil || *requested
		require.Equal(t, want, updated.CodexCLIOnly)
		require.Equal(t, want, repo.updated.CodexCLIOnly)
		require.Equal(t, []int64{existing.ID}, invalidator.groupIDs)
	}
}

// TestAdminGroupCodexClientPolicyUpdate 验证策略省略保留、显式重置与非法更新不落库。
func TestAdminGroupCodexClientPolicyUpdate(t *testing.T) {
	policy := GroupCodexClientPolicy{MinCLIVersion: "0.178.0", MinDesktopVersion: "26.1223.1", AllowAppServerClients: true}
	existing := &Group{ID: 42, Name: "policy", Platform: PlatformOpenAI, CodexCLIOnly: true, CodexClientPolicy: policy}
	repo := &groupRepoStubForAdmin{getByID: existing}
	svc := &adminServiceImpl{groupRepo: repo}
	updated, err := svc.UpdateGroup(context.Background(), 42, &UpdateGroupInput{})
	require.NoError(t, err)
	require.Equal(t, policy, updated.CodexClientPolicy)
	reset := GroupCodexClientPolicy{}
	updated, err = svc.UpdateGroup(context.Background(), 42, &UpdateGroupInput{CodexClientPolicy: &reset})
	require.NoError(t, err)
	require.Equal(t, reset, updated.CodexClientPolicy)
	invalid := GroupCodexClientPolicy{MinDesktopVersion: "bad"}
	repo.updated = nil
	_, err = svc.UpdateGroup(context.Background(), 42, &UpdateGroupInput{CodexClientPolicy: &invalid})
	require.Error(t, err)
	require.Nil(t, repo.updated)
}

// TestAdminGroupCodexCLIOnlyRejectsConflictingPolicies 防止两种互斥客户端限制将分组变成不可用。
func TestAdminGroupCodexCLIOnlyRejectsConflictingPolicies(t *testing.T) {
	repo := &groupRepoStubForAdmin{}
	svc := &adminServiceImpl{groupRepo: repo}
	_, err := svc.CreateGroup(context.Background(), &CreateGroupInput{
		Name: "conflict", Platform: PlatformAnthropic, RateMultiplier: 1, CodexCLIOnly: true, ClaudeCodeOnly: true,
	})
	require.Equal(t, "CONFLICTING_CLIENT_RESTRICTIONS", infraerrors.Reason(err))
	require.Nil(t, repo.created)

	repo.getByID = &Group{ID: 42, Platform: PlatformAnthropic, ClaudeCodeOnly: true}
	enabled := true
	_, err = svc.UpdateGroup(context.Background(), 42, &UpdateGroupInput{CodexCLIOnly: &enabled})
	require.Equal(t, "CONFLICTING_CLIENT_RESTRICTIONS", infraerrors.Reason(err))
	require.Nil(t, repo.updated)
}

// TestGroupDuplicatePreservesCodexCLIOnly 验证复制分组不会丢失客户端准入策略。
func TestGroupDuplicatePreservesCodexCLIOnly(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		policy := GroupCodexClientPolicy{MinCLIVersion: "0.178.0", MinDesktopVersion: "26.1223.1", AllowAppServerClients: true}
		cloned := cloneGroupForDuplicate(&Group{ID: 42, CodexCLIOnly: enabled, CodexClientPolicy: policy}, "copy")
		require.Equal(t, enabled, cloned.CodexCLIOnly)
		require.Equal(t, policy, cloned.CodexClientPolicy)
	}
}

// TestAPIKeyAuthSnapshotCodexCLIOnlyRoundtrip 验证 Redis 编解码及进程重建后仍执行同一分组限制。
func TestAPIKeyAuthSnapshotCodexCLIOnlyRoundtrip(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		groupID := int64(42)
		key := &APIKey{
			ID: 9, UserID: 8, Key: "test-group-policy", GroupID: &groupID, Status: StatusActive,
			User: &User{ID: 8, Status: StatusActive},
			Group: &Group{ID: groupID, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true, CodexCLIOnly: enabled,
				CodexClientPolicy: GroupCodexClientPolicy{Mode: "inherit", MinCLIVersion: "0.178.0", MinDesktopVersion: "26.1223.1", AllowAppServerClients: true}},
		}
		svc := &APIKeyService{}
		payload, err := json.Marshal(&APIKeyAuthCacheEntry{Snapshot: svc.snapshotFromAPIKey(context.Background(), key)})
		require.NoError(t, err)
		var cached APIKeyAuthCacheEntry
		require.NoError(t, json.Unmarshal(payload, &cached))
		recreatedService := &APIKeyService{}
		materialized, used, err := recreatedService.applyAuthCacheEntry(key.Key, &cached)
		require.NoError(t, err)
		require.True(t, used)
		require.NotNil(t, materialized.Group)
		require.Equal(t, enabled, materialized.Group.CodexCLIOnly)
		require.Equal(t, key.Group.CodexClientPolicy, materialized.Group.CodexClientPolicy)
		require.True(t, materialized.Group.Hydrated)
	}
	for _, version := range []int{30, 31} {
		_, used, err := (&APIKeyService{}).applyAuthCacheEntry("legacy", &APIKeyAuthCacheEntry{Snapshot: &APIKeyAuthSnapshot{Version: version}})
		require.NoError(t, err)
		require.False(t, used, "旧快照不能遗漏分组模式，必须回源")
	}
}
