//go:build unit

package handler

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// geminiResponsesDispatchUpstream 通过可重试响应检查调度后的原生请求，不执行计费或数据库写入。
type geminiResponsesDispatchUpstream struct {
	requests []*http.Request // 实际收到的原生请求。
}

// Do 记录请求并返回上游不可用，供外层验证换号与错误处理路径。
func (s *geminiResponsesDispatchUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	s.requests = append(s.requests, req)
	return &http.Response{StatusCode: 503, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"code":"no_available_provider","message":"no eligible provider"}}`))}, nil
}

// DoWithTLS 复用测试传输以满足上游接口契约。
func (s *geminiResponsesDispatchUpstream) DoWithTLS(req *http.Request, proxy string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return s.Do(req, proxy, accountID, concurrency)
}

// TestCompositeResponsesDispatchesNativeGemini 验证通用分组选择 Google 账号后不会向其发送 Anthropic 请求。
func TestCompositeResponsesDispatchesNativeGemini(t *testing.T) {
	gin.SetMode(gin.TestMode)
	groupID := int64(7100)
	group := &service.Group{ID: groupID, Hydrated: true, Platform: service.PlatformComposite, Status: service.StatusActive}
	account := &service.Account{
		ID: 7101, Platform: service.PlatformGemini, Type: service.AccountTypeAPIKey,
		Status: service.StatusActive, Schedulable: true, Concurrency: 1,
		Credentials:   map[string]any{"api_key": "fake-gemini-key"},
		AccountGroups: []service.AccountGroup{{AccountID: 7101, GroupID: groupID}},
	}
	h, cleanup := newTestGatewayHandler(t, group, []*service.Account{account})
	t.Cleanup(cleanup)
	cfg := &config.Config{RunMode: config.RunModeSimple}
	h.cfg = cfg
	upstream := &geminiResponsesDispatchUpstream{}
	h.geminiCompatService = service.NewGeminiMessagesCompatService(nil, nil, nil, nil, nil, nil, upstream, nil, cfg)
	body := []byte(`{"model":"gemini-4-carbon-high","input":"hi"}`)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	ctx := context.WithValue(context.Background(), ctxkey.Group, group)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body)).WithContext(ctx)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{
		ID: 7102, UserID: 7103, GroupID: &groupID, Group: group, Status: service.StatusActive,
		User: &service.User{ID: 7103, Concurrency: 10, Balance: 100},
	})
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 7103, Concurrency: 10})
	h.Responses(c)
	require.NotEmpty(t, upstream.requests)
	for _, req := range upstream.requests {
		require.Contains(t, req.URL.Path, "/v1beta/models/gemini-4-carbon-high:generateContent")
		require.Equal(t, "fake-gemini-key", req.Header.Get("x-goog-api-key"))
		require.Empty(t, req.Header.Get("anthropic-version"))
	}
	require.GreaterOrEqual(t, recorder.Code, 400)
}
