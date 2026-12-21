package service

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// ContentModerationActionInvalidPrompt 仅表示上游明确按使用政策拒绝提示词，不包括普通输入错误。
const ContentModerationActionInvalidPrompt = "invalid_prompt"

const invalidPromptMessageKey = "openai.invalid_prompt_rejection"

// 从同一个上游错误对象读取错误码和拒绝原因，避免把参数错误或回显的用户文本判为违规。
func invalidPromptRejectionMessage(payload []byte) string {
	err := gjson.GetBytes(payload, "response.error")
	if !err.IsObject() {
		err = gjson.GetBytes(payload, "error")
	}
	if !err.IsObject() && gjson.GetBytes(payload, "type").String() == "error" {
		err = gjson.ParseBytes(payload)
	}
	if !strings.EqualFold(strings.TrimSpace(err.Get("code").String()), ContentModerationActionInvalidPrompt) {
		return ""
	}
	message := strings.TrimSpace(err.Get("message").String())
	reason := strings.TrimSpace(strings.TrimPrefix(strings.ToLower(message), "invalid prompt:"))
	if !strings.HasPrefix(reason, "your prompt was flagged as potentially violating our usage policy") {
		return ""
	}
	return message
}

// 提示词拒绝属于当前请求，优先于账号池重试和临时冷却规则，避免同一拒绝换号后重复计次。
func isOpenAIPromptPolicy400(account *Account, status int, payload []byte) bool {
	return status == http.StatusBadRequest && account != nil && account.IsOpenAI() && invalidPromptRejectionMessage(payload) != ""
}

// 同一轮的 error 和 response.failed 可能携带同一次拒绝，只保留一个脱敏的原因，不复制请求或完整响应。
func markOpenAIInvalidPrompt(c *gin.Context, payload []byte) {
	if c == nil || c.GetString(invalidPromptMessageKey) != "" {
		return
	}
	if message := invalidPromptRejectionMessage(payload); message != "" {
		c.Set(invalidPromptMessageKey, trimRunes(redactContentModerationSecrets(message), maxModerationExcerptRunes*4))
	}
}

// TakeInvalidPromptRejection 在转发结束后取走本轮拒绝原因；长连接的下一轮不会复用上次命中。
func TakeInvalidPromptRejection(c *gin.Context) string {
	if c == nil {
		return ""
	}
	message := c.GetString(invalidPromptMessageKey)
	if message != "" {
		c.Set(invalidPromptMessageKey, "")
	}
	return message
}

// RecordInvalidPromptEvent 把上游拒绝提交到有界审核队列，按风控范围留证，不将用户输入加入哈希黑名单。
func (s *ContentModerationService) RecordInvalidPromptEvent(ctx context.Context, input ContentModerationCheckInput, message string, logOnly bool) {
	if s == nil || s.repo == nil || message == "" {
		return
	}
	snapshot, err := s.loadRuntimeSnapshot(ctx)
	if err != nil {
		slog.Warn("content_moderation.invalid_prompt_config_failed", "request_id", input.RequestID, "error", err)
		return
	}
	// 上游已作出拒绝，和 cyber_policy 一样不受前置审核模式、采样率或账号排除项影响。
	if !snapshot.riskControlEnabled || !snapshot.includesGroup(input.GroupID) || !snapshot.includesModel(input.Model) {
		return
	}
	cfg := snapshot.config
	input.Body = nil
	input.Provider = PlatformOpenAI
	log := s.buildLog(input, cfg, ContentModerationActionInvalidPrompt, true, ContentModerationActionInvalidPrompt, 1, nil, "", nil, nil, message)
	log.Mode = "post_upstream"
	log.CreatedAt = time.Now()
	if _, trusted := snapshot.allowlistedUsers[input.UserID]; logOnly || trusted {
		// 网关与审核白名单缓存独立刷新，任一侧识别为可信就只留证，后续也不追溯处罚。
		log.Mode = ContentModerationModeRiskControlLogOnly
	}
	s.enqueueRecord(input, cfg, log, "", false, !cfg.InvalidPromptExcludeFromBanCount)
}
