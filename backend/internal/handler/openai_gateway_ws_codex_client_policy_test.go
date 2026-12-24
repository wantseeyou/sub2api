package handler

import (
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// TestOpenAIResponsesWebSocketCodexBodyFingerprint 验证正文指纹在真实本地 WS 首帧与后续 turn 均先于上游转发。
func TestOpenAIResponsesWebSocketCodexBodyFingerprint(t *testing.T) {
	const allowed = `{"type":"response.create","model":"gpt-5.4","input":"hi","client_metadata":{"x-codex-window-id":"test"}}`
	const missing = `{"type":"response.create","model":"gpt-5.4","input":"hi"}`
	for _, mode := range []string{service.OpenAIWSIngressModePassthrough, service.OpenAIWSIngressModeDedicated, service.OpenAIWSIngressModeCtxPool} {
		t.Run(mode, func(t *testing.T) {
			admission := func(c *gin.Context) {
				signals := []openai.EngineFingerprintSignal{{Type: openai.FingerprintSignalBodyPath, Match: []string{"client_metadata.x-codex-window-id"}, Required: true}}
				c.Request = c.Request.WithContext(service.WithGroupCodexBodyFingerprint(c.Request.Context(), signals))
				c.Next()
			}
			runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
				archiveMiddleware: admission, ingressMode: mode, firstPayload: missing, firstFrameCloseExpected: true, closeReason: "body fingerprint",
			})
			runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
				archiveMiddleware: admission, ingressMode: mode, firstPayload: allowed, secondPayload: missing, secondTurnCloseExpected: true, closeReason: "body fingerprint",
			})
		})
	}
}
