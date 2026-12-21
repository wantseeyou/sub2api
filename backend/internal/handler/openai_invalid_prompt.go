package handler

import (
	"context"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

const invalidPromptSessionBlockedMsg = "该会话已被提示词安全策略屏蔽，请开启新会话 / This session is blocked by prompt policy. Start a new session."

// 本地拒绝需明确是哪个策略命中，不能把提示词拒绝归类为网络安全违规。
func sessionBlockClientError(key string) (code, message string) {
	if service.IsInvalidPromptSessionBlock(key) {
		return "session_blocked_by_invalid_prompt", invalidPromptSessionBlockedMsg
	}
	return "session_blocked_by_cyber_policy", cyberSessionBlockedClientMsg
}

// 在转发结束后消费本轮拒绝，不改变响应和计费；返回同一 WS 连接需要遵守的屏蔽时长。
func (h *OpenAIGatewayHandler) recordInvalidPromptIfMarked(c *gin.Context, apiKey *service.APIKey, account *service.Account, model string, body []byte) time.Duration {
	message := service.TakeInvalidPromptRejection(c)
	if message == "" || apiKey == nil || account == nil || !account.IsOpenAI() || service.GetOpsCyberPolicy(c) != nil {
		return 0
	}
	// 上游通用安全检测也会标记同一拒绝。由更具体的提示词策略记账，避免重复留证和计次。
	service.ClearOpsOpenAISafety(c)
	subject, _ := middleware.GetAuthSubjectFromContext(c)
	input := buildContentModerationInput(c, apiKey, subject, "", model, nil)
	if input.UserID == 0 {
		input.UserID = apiKey.UserID
	}
	if input.RequestID == "" {
		input.RequestID = c.Writer.Header().Get("X-Request-Id")
	}
	// 终态可能晚于客户端断开。只允许有界的同步缓存写入，确保下一次请求可以立即读到屏蔽。
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 500*time.Millisecond)
	defer cancel()
	logOnly := h.cyberPolicyLogOnly(c, apiKey)
	h.contentModerationService.RecordInvalidPromptEvent(ctx, input, message, logOnly)
	enabled, ttl := h.gatewayService.InvalidPromptSessionBlockRuntime(ctx)
	if !enabled || logOnly {
		return 0
	}
	// 有明确会话时不使用相似历史关联其他会话；无 ID 的客户端沿用既有的历史前缀匹配。
	var block service.CyberSessionBlock
	if key := service.CyberSessionExplicitBlockKey(apiKey.ID, c, body); key != "" {
		block = service.CyberSessionBlock{APIKeyID: apiKey.ID, Keys: []string{key}}
	} else {
		block = buildCyberSessionBlock(apiKey.ID, c, body)
	}
	h.gatewayService.MarkInvalidPromptSessionBlocked(ctx, block, ttl)
	return ttl
}
