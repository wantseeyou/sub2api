package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// RegistrationGroup 仅公开可选组的标识和名称，不暴露模型、费率或上游配置。
type RegistrationGroup struct {
	ID   int64  `json:"id"`   // 注册提交的分组 ID
	Name string `json:"name"` // 注册页展示名
}

// RegistrationPolicy 是邮箱注册提交时重新读取的有效策略。
type RegistrationPolicy struct {
	GroupEnabled     bool                // 是否必须选组
	AutoActivate     bool                // 选组后是否免审核
	UsernameRequired bool                // 是否必须提供用户名
	Groups           []RegistrationGroup // 当前可授权的有效分组
}

// GetRegistrationPolicy 在提交时重新校验开放范围，不信任页面缓存。
func (s *SettingService) GetRegistrationPolicy(ctx context.Context) (*RegistrationPolicy, error) {
	values, err := s.settingRepo.GetMultiple(ctx, []string{SettingKeyRegistrationGroupEnabled, SettingKeyRegistrationAutoActivate, SettingKeyRegistrationUsernameRequired, SettingKeyRegistrationGroupIDs})
	if err != nil {
		return nil, fmt.Errorf("read registration policy: %w", err)
	}
	return s.registrationPolicy(ctx, values)
}

// registrationPolicy 让公开列表和注册提交使用同一套有效组规则。
func (s *SettingService) registrationPolicy(ctx context.Context, values map[string]string) (*RegistrationPolicy, error) {
	enabled := values[SettingKeyRegistrationGroupEnabled] == "true"
	p := &RegistrationPolicy{GroupEnabled: enabled, AutoActivate: enabled && values[SettingKeyRegistrationAutoActivate] == "true", UsernameRequired: enabled || values[SettingKeyRegistrationUsernameRequired] == "true", Groups: []RegistrationGroup{}}
	if !enabled {
		return p, nil
	}
	ids := registrationGroupIDs(values[SettingKeyRegistrationGroupIDs])
	if len(ids) == 0 {
		return p, nil
	}
	groups, err := s.ListRegistrationGroups(ctx, ids)
	if err != nil {
		return nil, err
	}
	p.Groups = groups
	return p, nil
}

// registrationGroupIDs 缺失或损坏的白名单不授予任何分组。
func registrationGroupIDs(raw string) []int64 {
	var ids []int64
	if raw == "" || json.Unmarshal([]byte(raw), &ids) != nil || ids == nil {
		return []int64{}
	}
	return ids
}

// ListRegistrationGroups 批量过滤停用、删除及需要单独购买订阅的分组。
func (s *SettingService) ListRegistrationGroups(ctx context.Context, ids []int64) ([]RegistrationGroup, error) {
	reader, ok := s.defaultSubGroupReader.(interface {
		ListRegistrationGroups(context.Context, []int64) ([]RegistrationGroup, error)
	})
	if !ok {
		return nil, errors.New("registration group reader unavailable")
	}
	return reader.ListRegistrationGroups(ctx, ids)
}
