//go:build unit

package service

import (
	"context"
	"strings"
	"testing"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/stretchr/testify/require"
)

// TestRegistrationProfileValidation 防止伪造授权、重复选择及空白或过长用户名。
func TestRegistrationProfileValidation(t *testing.T) {
	policy := &RegistrationPolicy{GroupEnabled: true, Groups: []RegistrationGroup{{ID: 7}, {ID: 8}}}
	for _, ids := range [][]int64{nil, {}, {0}, {-1}, {9}, {7, 7}, {7, 8}} {
		_, err := newEmailRegistrationUser(policy, "张三", ids)
		require.ErrorIs(t, err, ErrRegistrationGroupInvalid)
	}
	_, err := newEmailRegistrationUser(policy, "　 ", []int64{7})
	require.Equal(t, "REGISTRATION_USERNAME_REQUIRED", infraerrors.Reason(err))

	ordinary := &RegistrationPolicy{UsernameRequired: true}
	_, err = newEmailRegistrationUser(ordinary, "", nil)
	require.Equal(t, "REGISTRATION_USERNAME_REQUIRED", infraerrors.Reason(err))
	for _, name := range []string{"a\x00b", strings.Repeat("中", 34)} {
		_, err = newEmailRegistrationUser(ordinary, name, nil)
		require.Equal(t, "REGISTRATION_USERNAME_INVALID", infraerrors.Reason(err))
	}
	name := strings.Repeat("中", 33) + "a"
	user, err := newEmailRegistrationUser(ordinary, name, []int64{7})
	require.NoError(t, err)
	require.Equal(t, name, user.Username)
	require.True(t, user.IsActive())
	require.Empty(t, user.AllowedGroups)
}

// emailRegistrationReader 模拟只开放一个标准组的注册配置。
type emailRegistrationReader struct {
	*defaultSubGroupReaderStub // 复用默认订阅的分组查询
}

// ListRegistrationGroups 返回已通过开放范围和状态校验的组。
func (emailRegistrationReader) ListRegistrationGroups(context.Context, []int64) ([]RegistrationGroup, error) {
	return []RegistrationGroup{{ID: 7, Name: "研发"}}, nil
}

// TestRegisterEmailGroupGrants 验证审核开关仅影响令牌和启用状态，保留默认订阅与所选分组。
func TestRegisterEmailGroupGrants(t *testing.T) {
	for _, auto := range []string{"true", "false"} {
		repo := &userRepoStub{nextID: 42}
		svc := newAuthService(repo, map[string]string{
			SettingKeyRegistrationEnabled:                 "true",
			SettingKeyRegistrationGroupEnabled:            "true",
			SettingKeyRegistrationGroupIDs:                "[7]",
			SettingKeyRegistrationAutoActivate:            auto,
			SettingKeyDefaultSubscriptions:                `[{"group_id":11,"validity_days":30}]`,
			SettingKeyAuthSourceDefaultEmailGrantOnSignup: "false",
		}, nil, nil)
		assigner := &defaultSubscriptionAssignerStub{}
		svc.defaultSubAssigner = assigner
		svc.settingService.SetDefaultSubscriptionGroupReader(emailRegistrationReader{&defaultSubGroupReaderStub{}})
		token, user, err := svc.RegisterEmail(context.Background(), "group@example.com", "password", "", "", "", "", "张三", []int64{7})
		require.NoError(t, err)
		require.Equal(t, auto == "true", user.IsActive())
		require.Equal(t, auto == "true", token != "")
		require.Equal(t, []int64{7}, user.AllowedGroups)
		require.Len(t, assigner.calls, 1)
		require.Equal(t, int64(11), assigner.calls[0].GroupID)
	}
}
