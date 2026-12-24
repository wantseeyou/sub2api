package middleware

import (
	"log/slog"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/requestmodel"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

const codexCLIAndDesktopOnlyMessage = "This group only allows Codex CLI and Codex Desktop"

// GroupCodexCLIOnly 在路由改写和账号调度前执行分组客户端准入，覆盖所有上游凭证和 WebSocket 升级。
func GroupCodexCLIOnly(settings *service.SettingService) gin.HandlerFunc {
	return func(c *gin.Context) {
		apiKey, ok := GetAPIKeyFromContext(c)
		if !ok || apiKey == nil || apiKey.Group == nil || !apiKey.Group.CodexCLIOnly {
			c.Next()
			return
		}
		// 用量和倍率自省不调用上游，保持管理工具读取自身用量的既有契约。
		switch c.Request.URL.Path {
		case "/v1/usage", "/antigravity/v1/usage", "/v1/sub2api/billing":
			c.Next()
			return
		}
		global := service.CodexRestrictionPolicy{EngineFingerprintSignals: openai.DefaultEngineFingerprintSignals}
		if settings != nil {
			global = settings.GetCodexRestrictionPolicy(c.Request.Context())
		}
		policy := apiKey.Group.CodexClientPolicy
		if service.GroupCodexClientPolicyInherits(policy) {
			var defaults service.CodexClientDefaults
			if settings != nil {
				var err error
				defaults, err = settings.GetCodexClientDefaults(c.Request.Context())
				if err != nil {
					// 继承规则不可读时不能退回无版本限制；独立覆盖的分组不依赖这次读取。
					slog.ErrorContext(c.Request.Context(), "failed to read Codex client defaults", "error", err)
					writeGroupCodexClientError(c, http.StatusServiceUnavailable, &service.CodexGroupClientViolation{Code: "codex_defaults_unavailable", Message: "Codex client defaults are temporarily unavailable"})
					c.Abort()
					return
				}
			}
			policy = service.ResolveGroupCodexClientPolicy(policy, defaults)
		}
		// 只读取入站身份；全局 ForceCodexCLI、白名单和 app-server 开关不能放宽分组客户端类型。
		identity, violation := service.ValidateGroupCodexClientHeaders(c.Request.Header, policy, global)
		if violation == nil && groupCodexFingerprintRequest(c) {
			signals := service.GroupCodexFingerprintSignals(global, identity.Kind)
			if !service.GroupCodexHeaderFingerprintAllowed(c.Request.Header, signals) {
				violation = &service.CodexGroupClientViolation{Code: "missing_engine_fingerprint", Message: "Codex engine fingerprint required by this group is missing"}
			} else {
				ctx := service.WithGroupCodexBodyFingerprint(c.Request.Context(), signals)
				c.Request = c.Request.WithContext(ctx)
				if !isResponsesWebSocketRoute(c) && !service.GroupCodexBodyFingerprintAllowed(ctx, nil) {
					// 仅配置正文指纹时预读一次；路由已先执行正文限制，下游复用原始正文。
					body, err := httputil.ReadRequestBodyWithPrealloc(c.Request)
					if err != nil {
						if !RejectRequestBodyReadError(c, "middleware.group_codex_client", err) {
							AbortWithRequestBodyReadFailure(c, "middleware.group_codex_client", err)
						}
						return
					}
					requestmodel.ResetRequestBody(c.Request, body)
					if !service.GroupCodexBodyFingerprintAllowed(ctx, body) {
						violation = &service.CodexGroupClientViolation{Code: "missing_engine_fingerprint", Message: "Codex engine fingerprint required by this group is missing"}
					}
				}
			}
		}
		if violation == nil {
			c.Request = c.Request.WithContext(service.WithVerifiedGroupCodexAdmission(c.Request.Context()))
			c.Next()
			return
		}
		service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalPolicyDenied)
		MarkIngressRejected(c, IngressRejectCodexClientNotAllowed)
		writeGroupCodexClientError(c, http.StatusForbidden, violation)
		c.Abort()
	}
}

// writeGroupCodexClientError 按入口协议返回客户端准入失败，避免 OpenAI 错误误用模型不存在的错误码。
func writeGroupCodexClientError(c *gin.Context, status int, violation *service.CodexGroupClientViolation) {
	path := c.Request.URL.Path
	switch {
	case strings.HasPrefix(path, "/v1beta") || strings.HasPrefix(path, "/antigravity/v1beta"):
		GoogleErrorWriter(c, status, violation.Message)
	case strings.Contains(path, "/messages"):
		AnthropicErrorWriter(c, status, violation.Message)
	default:
		errorType := "forbidden_error"
		if status >= http.StatusInternalServerError {
			errorType = "server_error"
		}
		c.JSON(status, gin.H{"error": gin.H{
			"type": errorType, "code": violation.Code, "message": violation.Message,
		}})
	}
}

// groupCodexFingerprintRequest 默认保护 POST 推理入口，仅豁免明确的资源管理和令牌估算操作。
func groupCodexFingerprintRequest(c *gin.Context) bool {
	if isResponsesWebSocketRoute(c) {
		return true
	}
	if c.Request.Method != http.MethodPost {
		return false
	}
	path := c.Request.URL.Path
	if strings.HasSuffix(path, "/files") || strings.HasSuffix(path, "/custom-voices") ||
		strings.HasSuffix(path, "/cachedContents") || strings.HasSuffix(path, "/messages/count_tokens") ||
		strings.HasSuffix(path, "/responses/input_tokens") || strings.HasSuffix(path, ":countTokens") {
		return false
	}
	// 取消批任务不产生新的推理，且与 multipart 文件暂存一样没有会话指纹契约。
	if strings.Contains(path, "/images/batches/") && strings.HasSuffix(path, "/cancel") {
		return false
	}
	return true
}
