package repository

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// TestRegisterGroupUnavailableAtWrite 验证提交时已失效的分组不会留下未获授权的用户。
func TestRegisterGroupUnavailableAtWrite(t *testing.T) {
	ctx := context.Background()
	repo, client := newUserEntRepo(t)
	group := client.Group.Create().SetName("研发").SetStatus(service.StatusDisabled).SaveX(ctx)
	user := &service.User{Email: "stale@example.com", Role: service.RoleUser, PasswordHash: "hash", Status: service.StatusActive, AllowedGroups: []int64{group.ID}}
	require.ErrorIs(t, repo.CreateWithEmailAliasGuard(ctx, user), service.ErrRegistrationGroupInvalid)
	client.Group.DeleteOneID(group.ID).ExecX(ctx)
	require.ErrorIs(t, repo.CreateWithEmailAliasGuardAndDomainLimit(ctx, user, "example.com"), service.ErrRegistrationGroupInvalid)
	require.Zero(t, client.User.Query().CountX(ctx))
}
