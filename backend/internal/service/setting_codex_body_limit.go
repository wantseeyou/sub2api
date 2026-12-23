package service

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"
)

const (
	// SettingKeyCodexMaxBodySizeMiB 限制 Codex 普通 HTTP 请求体和 WS 单条消息，不含上下文压缩。
	SettingKeyCodexMaxBodySizeMiB = "codex_max_body_size_mib"
	// DefaultCodexMaxBodySizeMiB 用于未配置上限的实例。
	DefaultCodexMaxBodySizeMiB = 64
	// MaxCodexBodySizeMiB 是后台可设的最大值，也是未显式配置时 Codex WS 接收压缩消息的硬上限。
	MaxCodexBodySizeMiB = 256
)

// cachedCodexBodyLimit 保存入口共享的上限快照，避免每次请求查询数据库。
type cachedCodexBodyLimit struct {
	bytes     int64     // HTTP 请求体或 WS 单条消息的最大字节数。
	expiresAt time.Time // 下次从数据库重新读取的时间。
}

// 后台和网关以同一规则处理缺失或损坏的历史配置。
func parseCodexMaxBodySizeMiB(raw string) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 1 || n > MaxCodexBodySizeMiB {
		return DefaultCodexMaxBodySizeMiB
	}
	return n
}

// GetCodexMaxBodySizeBytes 返回普通请求的字节上限，WS 连接在握手时取一次。
func (s *SettingService) GetCodexMaxBodySizeBytes(ctx context.Context) int64 {
	if s == nil || s.settingRepo == nil {
		return DefaultCodexMaxBodySizeMiB << 20
	}
	if cached := s.codexBodyLimitCache.Load(); cached != nil && time.Now().Before(cached.expiresAt) {
		return cached.bytes
	}

	// 冷读与后台保存后的缓存更新串行，防止较慢的旧查询覆盖刚生效的新上限。
	s.codexBodyLimitMu.Lock()
	defer s.codexBodyLimitMu.Unlock()
	cached := s.codexBodyLimitCache.Load()
	if cached != nil && time.Now().Before(cached.expiresAt) {
		return cached.bytes
	}
	dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), gatewayForwardingDBTimeout)
	defer cancel()
	raw, err := s.settingRepo.GetValue(dbCtx, SettingKeyCodexMaxBodySizeMiB)
	limit := int64(parseCodexMaxBodySizeMiB(raw)) << 20
	ttl := gatewayForwardingCacheTTL
	if err != nil && !errors.Is(err, ErrSettingNotFound) {
		// 数据库暂时不可用时保留已有上限，避免放宽管理员设置的较小值。
		slog.Warn("failed to read Codex request body limit", "error", err)
		if cached != nil {
			limit = cached.bytes
		}
		ttl = gatewayForwardingErrorTTL
	}
	s.codexBodyLimitCache.Store(&cachedCodexBodyLimit{bytes: limit, expiresAt: time.Now().Add(ttl)})
	return limit
}
