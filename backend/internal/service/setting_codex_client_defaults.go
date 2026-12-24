package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/domain"
)

// SettingKeyCodexClientDefaults 在 settings 表保存统一规则；是否启用限制始终属于分组。
const SettingKeyCodexClientDefaults = "codex_client_defaults"

// CodexClientDefaults 供管理 API 与网关共享统一规则，不能开启任何分组的限制。
type CodexClientDefaults = domain.CodexClientDefaults

// cachedCodexClientDefaults 保留可独立刷新的默认规则，避免逐请求查询数据库。
type cachedCodexClientDefaults struct {
	value     CodexClientDefaults // 最近成功读取或保存的默认规则。
	expiresAt time.Time           // 其他实例的变更最迟在 60 秒后重新读取。
}

// normalizeCodexClientDefaults 复用分组版本校验，同时保持全局设置不包含分组开关或继承模式。
func normalizeCodexClientDefaults(value CodexClientDefaults) (CodexClientDefaults, error) {
	policy, err := normalizeGroupCodexClientPolicy(GroupCodexClientPolicy{
		MinCLIVersion: value.MinCLIVersion, MinDesktopVersion: value.MinDesktopVersion, AllowAppServerClients: value.AllowAppServerClients,
	})
	return CodexClientDefaults{MinCLIVersion: policy.MinCLIVersion, MinDesktopVersion: policy.MinDesktopVersion,
		AllowAppServerClients: policy.AllowAppServerClients}, err
}

// GetCodexClientDefaults 返回当前统一规则；缺省为无版本下限，读取失败不会悄悄放宽限制。
func (s *SettingService) GetCodexClientDefaults(ctx context.Context) (CodexClientDefaults, error) {
	if cached := s.codexClientDefaultsCache.Load(); cached != nil && time.Now().Before(cached.expiresAt) {
		return cached.value, nil
	}
	s.codexClientDefaultsMu.Lock()
	defer s.codexClientDefaultsMu.Unlock()
	if cached := s.codexClientDefaultsCache.Load(); cached != nil && time.Now().Before(cached.expiresAt) {
		return cached.value, nil
	}
	dbCtx, cancel := context.WithTimeout(ctx, codexRestrictionPolicyDBTimeout)
	defer cancel()
	raw, err := s.settingRepo.GetValue(dbCtx, SettingKeyCodexClientDefaults)
	if err != nil && !errors.Is(err, ErrSettingNotFound) {
		return CodexClientDefaults{}, fmt.Errorf("read Codex client defaults: %w", err)
	}
	var value CodexClientDefaults
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &value); err != nil {
			return CodexClientDefaults{}, fmt.Errorf("decode Codex client defaults: %w", err)
		}
	}
	value, err = normalizeCodexClientDefaults(value)
	if err != nil {
		return CodexClientDefaults{}, fmt.Errorf("invalid stored Codex client defaults: %w", err)
	}
	s.codexClientDefaultsCache.Store(&cachedCodexClientDefaults{value: value, expiresAt: time.Now().Add(codexRestrictionPolicyCacheTTL)})
	return value, nil
}

// SetCodexClientDefaults 只更新统一规则，提交成功后刷新本实例缓存，不改写任何分组或 Key。
func (s *SettingService) SetCodexClientDefaults(ctx context.Context, value CodexClientDefaults) (CodexClientDefaults, error) {
	value, err := normalizeCodexClientDefaults(value)
	if err != nil {
		return CodexClientDefaults{}, err
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return CodexClientDefaults{}, err
	}
	s.codexClientDefaultsMu.Lock()
	defer s.codexClientDefaultsMu.Unlock()
	dbCtx, cancel := context.WithTimeout(ctx, codexRestrictionPolicyDBTimeout)
	defer cancel()
	if err := s.settingRepo.Set(dbCtx, SettingKeyCodexClientDefaults, string(encoded)); err != nil {
		return CodexClientDefaults{}, fmt.Errorf("save Codex client defaults: %w", err)
	}
	s.codexClientDefaultsCache.Store(&cachedCodexClientDefaults{value: value, expiresAt: time.Now().Add(codexRestrictionPolicyCacheTTL)})
	return value, nil
}
