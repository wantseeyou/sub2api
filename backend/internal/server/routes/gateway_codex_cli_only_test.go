package routes

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// TestGatewayRoutesCodexCLIOnly 验证所有推理别名和 WS 握手都在账号调度前执行分组客户端准入。
func TestGatewayRoutesCodexCLIOnly(t *testing.T) {
	router := newGatewayRoutesTestRouterWithGroup(&service.Group{Platform: service.PlatformOpenAI, CodexCLIOnly: true})
	for _, route := range [][2]string{
		{"POST", "/v1/responses"}, {"POST", "/v1/responses/compact"},
		{"POST", "/responses"}, {"POST", "/responses/compact"},
		{"POST", "/backend-api/codex/responses"}, {"POST", "/backend-api/codex/responses/compact"},
		{"POST", "/v1/chat/completions"}, {"POST", "/chat/completions"},
		{"POST", "/v1/messages"}, {"POST", "/messages/count_tokens"},
		{"POST", "/v1/embeddings"}, {"POST", "/v1/files"},
		{"GET", "/v1/models"}, {"GET", "/models"}, {"GET", "/backend-api/codex/models"},
		{"GET", "/v1/responses"}, {"GET", "/responses"}, {"GET", "/backend-api/codex/responses"},
		{"GET", "/antigravity/models"},
	} {
		t.Run(route[0]+route[1], func(t *testing.T) {
			request := httptest.NewRequest(route[0], route[1], strings.NewReader(`{"model":"gpt-5.4","input":"hi"}`))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("User-Agent", "codex_vscode/0.146.1")
			if route[0] == "GET" && strings.HasSuffix(route[1], "/responses") {
				request.Header.Set("Connection", "Upgrade")
				request.Header.Set("Upgrade", "websocket")
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, request)
			require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), "Codex CLI and Codex Desktop")
		})
	}
}
