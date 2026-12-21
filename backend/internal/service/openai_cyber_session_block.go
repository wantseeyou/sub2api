package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
)

// CyberSessionBlockStore 是 cyber 会话屏蔽表的存取接口。
// repository 层 gatewayCache 附带实现（类型断言探测接入，不改 GatewayCache
// 共享接口）；测试 stub 不实现时屏蔽能力自动降级关闭。
type CyberSessionBlockStore interface {
	SetCyberSessionBlocked(ctx context.Context, block CyberSessionBlock, ttl time.Duration) error
	// CyberSessionTranscriptLengths returns the recorded transcript block
	// lengths of the API key, or none when the source scope is inactive.
	CyberSessionTranscriptLengths(ctx context.Context, apiKeyID int64, scopeKey string) ([]int, error)
	FindCyberSessionBlocked(ctx context.Context, keys []string) (string, error)
}

// CyberSessionBlock is one cyber hit to persist. Keys are exact block keys;
// TranscriptLengths records the history length of each transcript key among
// them and, like ScopeKey, is only meaningful for transcript matching.
type CyberSessionBlock struct {
	APIKeyID          int64
	ScopeKey          string
	Keys              []string
	TranscriptLengths []int
}

// CyberSessionExplicitBlockKey returns an inexpensive exact key when the
// client supplies a stable session signal (OpenAI session headers /
// prompt_cache_key, or Claude Code X-Claude-Code-Session-Id / structured
// metadata.user_id session UUID).
func CyberSessionExplicitBlockKey(apiKeyID int64, c *gin.Context, body []byte) string {
	sessionID := explicitOpenAISessionID(c, body)
	if sessionID == "" {
		sessionID = ClaudeCodeSessionIDFromHeader(c)
	}
	if sessionID == "" && len(body) > 0 {
		if rawUserID := strings.TrimSpace(openAIRequestPayloadView(body).Get("metadata.user_id").String()); rawUserID != "" {
			if parsed := ParseMetadataUserID(rawUserID); parsed != nil && strings.TrimSpace(parsed.SessionID) != "" {
				sessionID = strings.TrimSpace(parsed.SessionID)
			}
		}
	}
	return hashCyberSessionBlockKey(apiKeyID, sessionID)
}

// CyberSessionScopeKey is a coarse, non-blocking fingerprint used only to
// avoid transcript parsing and MGET for sources that never produced a hit.
func CyberSessionScopeKey(apiKeyID int64, clientIP, userAgent string) string {
	if apiKeyID <= 0 {
		return ""
	}
	raw := "cyber-scope:v1|api_key=" + strconv.FormatInt(apiKeyID, 10) +
		"|ip=" + strings.TrimSpace(clientIP) +
		"|ua=" + NormalizeSessionUserAgent(userAgent)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func hashCyberSessionBlockKey(apiKeyID int64, raw string) string {
	if raw == "" {
		return ""
	}
	isolated := isolateOpenAISessionID(apiKeyID, raw)
	sum := sha256.Sum256([]byte(isolated))
	return hex.EncodeToString(sum[:])
}

// cyberSessionBlockStore 探测 cache 是否具备屏蔽存储能力。
// 注意：若未来以装饰器包装 GatewayCache（如日志/指标装饰器），该装饰器必须同时实现
// CyberSessionBlockStore，否则会话屏蔽能力将静默降级关闭
// （编译断言 var _ service.CyberSessionBlockStore = (*gatewayCache)(nil) 只覆盖
// *gatewayCache 本体，无法覆盖其外层包装）。
func (s *OpenAIGatewayService) cyberSessionBlockStore() CyberSessionBlockStore {
	if s == nil || s.cache == nil {
		return nil
	}
	store, ok := s.cache.(CyberSessionBlockStore)
	if !ok {
		return nil
	}
	return store
}

// CyberSessionBlockRuntime 返回 (开关, TTL)。开关默认关。
// 委托给 SettingService.GetCyberSessionBlockRuntime，进程内缓存避免热路径 DB 往返。
func (s *OpenAIGatewayService) CyberSessionBlockRuntime(ctx context.Context) (bool, time.Duration) {
	if s == nil || s.settingService == nil {
		return false, time.Hour
	}
	return s.settingService.GetCyberSessionBlockRuntime(ctx)
}

// MarkCyberSessionBlocked 把会话写入屏蔽表（写入点：cyber 命中后）。
// 开关关闭、key 为空或存储不可用时静默跳过。
func (s *OpenAIGatewayService) MarkCyberSessionBlocked(ctx context.Context, block CyberSessionBlock) {
	if s == nil || len(block.Keys) == 0 {
		return
	}
	enabled, ttl := s.CyberSessionBlockRuntime(ctx)
	if !enabled {
		return
	}
	store := s.cyberSessionBlockStore()
	if store == nil {
		return
	}
	if err := store.SetCyberSessionBlocked(ctx, block, ttl); err != nil {
		logger.LegacyPrintf("service.openai_gateway", "cyber session block write failed: err=%v", err)
	}
}

// 提示词屏蔽使用独立键空间；旧 cyber 的 Redis 键和有效期保持不变。
const invalidPromptSessionPrefix = "invalid_prompt:"

// IsInvalidPromptSessionBlock 区分两类屏蔽原因，供索引隔离和客户端错误分类使用。
func IsInvalidPromptSessionBlock(key string) bool {
	return strings.HasPrefix(key, invalidPromptSessionPrefix)
}

// InvalidPromptSessionBlockRuntime 返回提示词拒绝的独立会话屏蔽开关和时长，缺省关闭。
func (s *OpenAIGatewayService) InvalidPromptSessionBlockRuntime(ctx context.Context) (bool, time.Duration) {
	if s == nil || s.settingService == nil {
		return false, time.Hour
	}
	cfg := s.settingService.sessionBlockRuntime(ctx)
	return cfg.invalidPromptEnabled, cfg.invalidPromptTTL
}

// 无会话 ID 时来源也是精确键的一部分；共享 API Key 的不同客户端不能互相命中相同历史。
func invalidPromptTranscriptPrefix(scope string) string {
	return invalidPromptSessionPrefix + scope + ":"
}

// MarkInvalidPromptSessionBlocked 为本次命中的会话写入独立屏蔽键，不修改调用方提供的键。
func (s *OpenAIGatewayService) MarkInvalidPromptSessionBlocked(ctx context.Context, block CyberSessionBlock, ttl time.Duration) {
	store := s.cyberSessionBlockStore()
	if store == nil || len(block.Keys) == 0 || ttl <= 0 {
		return
	}
	prefix := invalidPromptSessionPrefix
	if block.ScopeKey != "" {
		prefix = invalidPromptTranscriptPrefix(block.ScopeKey)
		block.ScopeKey = invalidPromptSessionPrefix + block.ScopeKey
	}
	keys := make([]string, len(block.Keys))
	for i, key := range block.Keys {
		keys[i] = prefix + key
	}
	block.Keys = keys
	if err := store.SetCyberSessionBlocked(ctx, block, ttl); err != nil {
		logger.LegacyPrintf("service.openai_gateway", "invalid_prompt session block write failed: err=%v", err)
	}
}

// FindCyberSessionBlockedForRequest 查找已启用的两类会话屏蔽，返回带来源的命中键；缓存失败时放行。
func (s *OpenAIGatewayService) FindCyberSessionBlockedForRequest(ctx context.Context, apiKeyID int64, c *gin.Context, body []byte, clientIP, userAgent string) string {
	cyber, _ := s.CyberSessionBlockRuntime(ctx)
	prompt, _ := s.InvalidPromptSessionBlockRuntime(ctx)
	if !cyber && !prompt {
		return ""
	}
	return s.findSessionBlock(ctx, apiKeyID, c, body, clientIP, userAgent, cyber, prompt)
}

// InvalidPromptTurnBlocked 在后续 WS 轮次检查其他连接写入的屏蔽，不改变现有 cyber 连接策略。
func (s *OpenAIGatewayService) InvalidPromptTurnBlocked(ctx context.Context, apiKeyID int64, c *gin.Context, body []byte, clientIP, userAgent string) bool {
	return s.findSessionBlock(ctx, apiKeyID, c, body, clientIP, userAgent, false, true) != ""
}

// 只查询调用方启用的策略；两者均启用时显式会话键只需一次批量读取。
func (s *OpenAIGatewayService) findSessionBlock(ctx context.Context, apiKeyID int64, c *gin.Context, body []byte, clientIP, userAgent string, cyber, prompt bool) string {
	store := s.cyberSessionBlockStore()
	if store == nil {
		return ""
	}
	if explicitKey := CyberSessionExplicitBlockKey(apiKeyID, c, body); explicitKey != "" {
		// 同一把 Key 下有明确会话 ID 时，提示词拒绝不应误伤拥有相同历史的新会话。
		keys := make([]string, 0, 2)
		if cyber {
			keys = append(keys, explicitKey)
		}
		if prompt {
			keys = append(keys, invalidPromptSessionPrefix+explicitKey)
			prompt = false
		}
		key, err := store.FindCyberSessionBlocked(ctx, keys)
		if err != nil {
			logger.LegacyPrintf("service.openai_gateway", "explicit session block read failed: err=%v", err)
			return ""
		}
		if key != "" || !cyber {
			return key
		}
	}
	scope := CyberSessionScopeKey(apiKeyID, clientIP, userAgent)
	if cyber {
		if key := findBlockedTranscript(ctx, store, apiKeyID, body, scope, ""); key != "" {
			return key
		}
	}
	if prompt {
		return findBlockedTranscript(ctx, store, apiKeyID, body, scope, invalidPromptSessionPrefix)
	}
	return ""
}

// 只按该策略和来源已记录的长度复算历史前缀，最终必须精确匹配，不能仅凭长度拦截。
func findBlockedTranscript(ctx context.Context, store CyberSessionBlockStore, apiKeyID int64, body []byte, scope, prefix string) string {
	lengths, err := store.CyberSessionTranscriptLengths(ctx, apiKeyID, prefix+scope)
	if err != nil {
		logger.LegacyPrintf("service.openai_gateway", "session block scope read failed: err=%v", err)
		return ""
	}
	keys := cyberSessionTranscriptKeysAt(apiKeyID, body, lengths)
	if len(keys) == 0 {
		return ""
	}
	if prefix == invalidPromptSessionPrefix {
		keyPrefix := invalidPromptTranscriptPrefix(scope)
		for i := range keys {
			keys[i] = keyPrefix + keys[i]
		}
	}
	key, err := store.FindCyberSessionBlocked(ctx, keys)
	if err != nil {
		logger.LegacyPrintf("service.openai_gateway", "session block batch read failed: err=%v", err)
		return ""
	}
	return key
}

func (s *GatewayService) cyberSessionBlockStore() CyberSessionBlockStore {
	if s == nil || s.cache == nil {
		return nil
	}
	store, ok := s.cache.(CyberSessionBlockStore)
	if !ok {
		return nil
	}
	return store
}

// CyberSessionBlockRuntime returns (enabled, ttl) for Anthropic/generic gateway paths.
func (s *GatewayService) CyberSessionBlockRuntime(ctx context.Context) (bool, time.Duration) {
	if s == nil || s.settingService == nil {
		return false, time.Hour
	}
	return s.settingService.GetCyberSessionBlockRuntime(ctx)
}

// CyberPolicyLogOnly reports whether the API key owner is on the cyber/safeguard allowlist.
func (s *GatewayService) CyberPolicyLogOnly(ctx context.Context, apiKey *APIKey) bool {
	return s != nil && apiKey != nil && s.settingService != nil && s.settingService.IsCyberPolicyUserAllowlisted(ctx, apiKey.UserID)
}

// MarkCyberSessionBlocked writes a blocked session entry from Anthropic/generic gateway paths.
func (s *GatewayService) MarkCyberSessionBlocked(ctx context.Context, block CyberSessionBlock) {
	if s == nil || len(block.Keys) == 0 {
		return
	}
	enabled, ttl := s.CyberSessionBlockRuntime(ctx)
	if !enabled {
		return
	}
	store := s.cyberSessionBlockStore()
	if store == nil {
		return
	}
	if err := store.SetCyberSessionBlocked(ctx, block, ttl); err != nil {
		logger.LegacyPrintf("service.gateway", "cyber session block write failed: err=%v", err)
	}
}

// FindCyberSessionBlockedForRequest checks whether the session is locally blocked on Anthropic/generic gateway paths.
func (s *GatewayService) FindCyberSessionBlockedForRequest(ctx context.Context, apiKeyID int64, c *gin.Context, body []byte, clientIP, userAgent string) string {
	enabled, _ := s.CyberSessionBlockRuntime(ctx)
	if !enabled {
		return ""
	}
	store := s.cyberSessionBlockStore()
	if store == nil {
		return ""
	}
	if explicitKey := CyberSessionExplicitBlockKey(apiKeyID, c, body); explicitKey != "" {
		key, err := store.FindCyberSessionBlocked(ctx, []string{explicitKey})
		if err != nil {
			logger.LegacyPrintf("service.gateway", "cyber explicit session read failed: err=%v", err)
			return ""
		}
		if key != "" {
			return key
		}
	}
	lengths, err := store.CyberSessionTranscriptLengths(ctx, apiKeyID, CyberSessionScopeKey(apiKeyID, clientIP, userAgent))
	if err != nil {
		logger.LegacyPrintf("service.gateway", "cyber session scope read failed: err=%v", err)
		return ""
	}
	keys := cyberSessionTranscriptKeysAt(apiKeyID, body, lengths)
	if len(keys) == 0 {
		return ""
	}
	key, err := store.FindCyberSessionBlocked(ctx, keys)
	if err != nil {
		logger.LegacyPrintf("service.gateway", "cyber session block batch read failed: err=%v", err)
		return ""
	}
	return key
}
