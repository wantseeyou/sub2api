//go:build unit

package admin

import (
	"context"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// registrationReader 仅提供一个有效分组，以模拟失效和重复选择。
type registrationReader struct {
	service.DefaultSubscriptionGroupReader // 复用已有分组读取接口
}

// ListRegistrationGroups 模拟数据库按 ID 过滤和去重后的结果。
func (registrationReader) ListRegistrationGroups(_ context.Context, ids []int64) ([]service.RegistrationGroup, error) {
	for _, id := range ids {
		if id == 7 {
			return []service.RegistrationGroup{{ID: 7, Name: "研发"}}, nil
		}
	}
	return nil, nil
}

// TestRegistrationSettings 验证管理页分开保存不会互相覆盖，且公开配置只输出可选组。
func TestRegistrationSettings(t *testing.T) {
	h, repo := newStepUpSwitchTestHandler(t, map[string]string{})
	svc := h.settingService
	svc.SetDefaultSubscriptionGroupReader(registrationReader{})
	ctx := context.Background()
	defaults, err := svc.GetPublicSettings(ctx)
	require.NoError(t, err)
	require.False(t, defaults.SkipHomepage || defaults.RegistrationUsernameRequired || defaults.RegistrationGroupEnabled || defaults.RegistrationEmailDropdown)
	for _, ids := range [][]int64{nil, {8}, {7, 7}} {
		rec := doUpdateSettings(t, h, map[string]any{"registration_group_enabled": true, "registration_group_ids": ids}, nil)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Empty(t, repo.values[service.SettingKeyRegistrationGroupEnabled])
	}
	rec := doUpdateSettings(t, h, map[string]any{"registration_group_enabled": true, "registration_group_ids": []int64{7}, "registration_auto_activate": true}, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = doUpdateSettings(t, h, map[string]any{"skip_homepage": true, "registration_username_required": true, "registration_email_dropdown": true}, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	policy, err := svc.GetRegistrationPolicy(ctx)
	require.NoError(t, err)
	require.True(t, policy.GroupEnabled && policy.AutoActivate)
	payload, err := svc.GetPublicSettingsForInjection(ctx)
	require.NoError(t, err)
	public := payload.(*service.PublicSettingsInjectionPayload)
	require.True(t, public.SkipHomepage && public.RegistrationEmailDropdown && public.RegistrationUsernameRequired && public.RegistrationGroupEnabled)
	require.Equal(t, []service.RegistrationGroup{{ID: 7, Name: "研发"}}, public.RegistrationGroups)
	rec = doUpdateSettings(t, h, map[string]any{"registration_group_enabled": false}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	policy, err = svc.GetRegistrationPolicy(ctx)
	require.NoError(t, err)
	require.True(t, policy.UsernameRequired)
	require.False(t, policy.AutoActivate)
	require.Empty(t, policy.Groups)
}
