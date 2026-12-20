//go:build unit

package handler

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/requestarchive"
	"github.com/Wei-Shaw/sub2api/internal/securityaudit"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	ws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 创建独立的网关测试归档，用户 88 的任何 Key 均不能入队。
func newGatewayArchiveFixture(t *testing.T) (*requestarchive.Archive, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "archive")
	a := requestarchive.New(&config.Config{RequestArchive: config.RequestArchiveConfig{Enabled: true, Directory: dir, RetentionDays: 7, ExcludeUserIDs: []int64{88}}})
	require.NotNil(t, a)
	t.Cleanup(func() { require.NoError(t, a.Shutdown(context.Background())) })
	return a, dir
}

// 验证普通命令行解压可以逐条取回 JSON，且没有认证字段泄露。
func gatewayArchiveRows(t *testing.T, dir string) []gjson.Result {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*", "*.jsonl.zst"))
	require.NoError(t, err)
	var rows []gjson.Result
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		dec, err := zstd.NewReader(bytes.NewReader(raw))
		require.NoError(t, err)
		plain, err := io.ReadAll(dec)
		dec.Close()
		require.NoError(t, err)
		require.NotContains(t, string(plain), "private-header-value")
		for _, row := range bytes.Split(bytes.TrimSpace(plain), []byte("\n")) {
			require.True(t, json.Valid(row))
			rows = append(rows, gjson.ParseBytes(row))
		}
	}
	return rows
}

// 验证压缩入站、业务改写、被排除账号换号后延迟拦截和即时拒绝都能定位客户端原文。
func TestGatewayRequestArchiveHTTP(t *testing.T) {
	gin.SetMode(gin.TestMode)
	a, dir := newGatewayArchiveFixture(t)
	svc, coord := newDeferredModerationTestSuite(t, nil)
	direct := securityaudit.NewCoordinator(nil, stubBlockingPromptEngine{})
	const start = `{"model":"client","messages":[{"role":"system","content":"sys"},{"role":"user","content":"old"},{"role":"assistant","content":"reply"},{"role":"tool","content":"file"},{"role":"user","content":"`
	const end = `risky-secret"}]}`
	raw := start + strings.Repeat("a", 1<<20-len(start)-len(end)) + end
	var compressed bytes.Buffer
	z := gzip.NewWriter(&compressed)
	_, err := z.Write([]byte(raw))
	require.NoError(t, err)
	require.NoError(t, z.Close())
	request := func(user, key int64, mode string) int {
		group := int64(7)
		apiKey := &service.APIKey{ID: key, GroupID: &group, Group: &service.Group{ID: group, Platform: service.PlatformOpenAI}}
		subject := middleware.AuthSubject{UserID: user}
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set(string(middleware.ContextKeyUser), subject)
			c.Set(string(middleware.ContextKeyAPIKey), apiKey)
			c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkey.RequestID, "same-id"))
			c.Next()
		}, GatewayRequestFields(a))
		r.POST("/v1/chat/completions", func(c *gin.Context) {
			data, err := io.ReadAll(c.Request.Body)
			require.NoError(t, err)
			require.Equal(t, raw, string(data))
			changed := bytes.Replace(data, []byte("client"), []byte("mapped"), 1)
			protocol := service.ContentModerationProtocolOpenAIChat
			switch mode {
			case "deferred":
				decision := runSecurityAudit(c, nil, coord, svc, apiKey, subject, protocol, "client", changed, "http")
				require.True(t, decision.AllowNextStage)
				require.Nil(t, checkSelectedAccountModeration(c, 101))
				require.Equal(t, securityaudit.DecisionBlock, checkSelectedAccountModeration(c, 202).Kind)
				require.Equal(t, securityaudit.DecisionBlock, checkSelectedAccountModeration(c, 303).Kind)
				c.AbortWithStatus(http.StatusForbidden)
			case "flag", "unavailable":
				engine := &handlerPromptEngine{mode: securityaudit.ModeBlocking, decision: &securityaudit.PromptDecision{Kind: securityaudit.DecisionFlag, AllowNextStage: true}}
				if mode == "unavailable" {
					engine.err = context.DeadlineExceeded
				}
				d := runSecurityAudit(c, nil, securityaudit.NewCoordinator(nil, engine), nil, apiKey, subject, protocol, "client", changed, "http")
				if mode == "flag" {
					require.Equal(t, securityaudit.DecisionFlag, d.Kind)
				} else {
					require.Equal(t, securityaudit.DecisionUnavailable, d.Kind)
				}
				c.Status(d.HTTPStatus)
			case "video":
				require.Nil(t, runSecurityAudit(c, nil, nil, nil, apiKey, subject, protocol, "client", changed, "http"))
				moderate := (&OpenAIGatewayHandler{securityAuditCoordinator: direct}).buildVideoFrameModerator(c, nil, apiKey, subject, "client")
				require.Error(t, moderate(c.Request.Context(), []string{"data:image/png;base64,YWJj"}))
			case "immediate":
				decision := runSecurityAudit(c, nil, direct, nil, apiKey, subject, protocol, "client", changed, "http")
				require.Equal(t, securityaudit.DecisionBlock, decision.Kind)
				c.AbortWithStatus(http.StatusForbidden)
			default:
				require.Nil(t, runSecurityAudit(c, nil, nil, nil, apiKey, subject, protocol, "client", changed, "http"))
				if mode == "error" {
					c.AbortWithStatus(http.StatusBadGateway)
					return
				}
				c.Status(http.StatusOK)
			}
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(compressed.Bytes()))
		req.Header.Set("Content-Encoding", "gzip")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer private-header-value")
		req.Header.Set("X-Api-Key", "private-header-value")
		req.Header.Set("X-Claude-Code-Session-Id", mode)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec.Code
	}
	require.Equal(t, 403, request(11, 1, "deferred"))
	require.Equal(t, 403, request(11, 1, "immediate"))
	require.Equal(t, 403, request(11, 1, "video"))
	require.Equal(t, 200, request(11, 1, "off"))
	require.Equal(t, 502, request(11, 1, "error"))
	require.Equal(t, 200, request(11, 1, "flag"))
	require.Equal(t, 503, request(11, 1, "unavailable"))
	require.Equal(t, 403, request(88, 1, "deferred"))
	require.Equal(t, 403, request(88, 2, "immediate"))
	require.Equal(t, 200, request(88, 2, "off"))
	require.NoError(t, a.Shutdown(t.Context()))
	rows := gatewayArchiveRows(t, dir)
	require.Len(t, rows, 7)
	shots := gatewayArchiveRows(t, filepath.Join(dir, "blocked"))
	require.Len(t, shots, 3)
	for i, row := range rows {
		require.EqualValues(t, 11, row.Get("user_id").Int())
		require.Equal(t, "same-id", row.Get("request_id").Str)
		require.Equal(t, []string{"deferred", "immediate", "video", "off", "error", "flag", "unavailable"}[i], row.Get("session_id").Str)
		require.Equal(t, strings.Repeat("a", 1<<20-len(start)-len(end))+"risky-secret", row.Get("input.1").Str)
		require.False(t, row.Get("body").Exists())
		require.NotContains(t, row.Raw, "reply")
		require.Equal(t, i < 3, row.Get("blocked").Bool())
		if i < 3 {
			require.Equal(t, raw, shots[i].Get("body").Str)
			require.Equal(t, row.Get("record_id").Str, shots[i].Get("record_id").Str)
		}
	}
}

// 走真实 WS 首帧、后续帧和本地上游，检查同文提问与独立用量记录。
func TestGatewayRequestArchiveWebSocket(t *testing.T) {
	for _, mode := range []string{service.OpenAIWSIngressModeCtxPool, service.OpenAIWSIngressModePassthrough} {
		t.Run(mode, func(t *testing.T) {
			a, dir := newGatewayArchiveFixture(t)
			const frame = `{"type":"response.create","model":"gpt-5.6-sol","input":"继续","stream":false}`
			got := runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{firstPayload: frame, secondPayload: frame, ingressMode: mode, archiveMiddleware: GatewayRequestFields(a)})
			require.Len(t, got.logs, 2)
			require.NoError(t, a.Shutdown(t.Context()))
			rows := gatewayArchiveRows(t, dir)
			require.Len(t, rows, 2)
			require.NotEqual(t, rows[0].Get("record_id").Str, rows[1].Get("record_id").Str)
			for _, row := range rows {
				require.Equal(t, "继续", row.Get("input.0").Str)
			}
			require.Empty(t, gatewayArchiveRows(t, filepath.Join(dir, "blocked")))
		})
	}
}

// 复现后续帧换号重放：重审只改当前帧的判定，不能另建记录或把重放正文当作原文。
func TestGatewayRequestArchiveWSRetry(t *testing.T) {
	a, dir := newGatewayArchiveFixture(t)
	svc, _ := newDeferredModerationTestSuite(t, nil)
	group := int64(7)
	apiKey := &service.APIKey{ID: 1, GroupID: &group, Group: &service.Group{ID: group, Platform: service.PlatformOpenAI}}
	subject := middleware.AuthSubject{UserID: 11}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
	capture := &gatewayArchive{store: a, meta: requestarchive.Metadata{UserID: 11, APIKeyID: 1}}
	c.Set(archiveContextKey, capture)
	const raw = "  " + `{"type":"response.create","model":"client","input":"risky-secret"}` + "\n"
	const protocol = service.ContentModerationProtocolOpenAIResponses
	capture.start(2, []byte(raw))
	runSecurityAudit(c, nil, nil, nil, apiKey, subject, protocol, "client", []byte(raw), "subsequent_turn")
	capture.finish(1)
	capture.remapRetry()
	require.Nil(t, resetWSRetryAccountModeration(c, nil, svc, apiKey, subject, protocol, "replay", []byte(strings.Replace(raw, "client", "replay", 1))))
	require.Equal(t, securityaudit.DecisionBlock, checkSelectedAccountModeration(c, 202).Kind)
	capture.finish(1)
	capture.finish(0)
	require.NoError(t, a.Shutdown(t.Context()))
	rows := gatewayArchiveRows(t, dir)
	require.Len(t, rows, 1)
	shots := gatewayArchiveRows(t, filepath.Join(dir, "blocked"))
	require.Len(t, shots, 1)
	require.Equal(t, raw, shots[0].Get("body").Str)
	require.Equal(t, "client", rows[0].Get("model").Str)
	require.True(t, rows[0].Get("blocked").Bool())
}

// 客户端已收到 202 时后台还没有选定账号；实际拦截必须落在原始请求上。
func TestGatewayRequestArchiveAsyncImage(t *testing.T) {
	a, dir := newGatewayArchiveFixture(t)
	svc, coord := newDeferredModerationTestSuite(t, nil)
	store := &asyncImageMemoryStore{tasks: make(map[string]*service.ImageTaskRecord)}
	tasks := service.NewImageTaskServiceWithUploader(store, nil, time.Hour, time.Minute)
	h := &AsyncImageHandler{tasks: tasks, openAI: &OpenAIGatewayHandler{contentModerationService: svc, securityAuditCoordinator: coord}}
	release := make(chan struct{})
	result := make(chan *securityaudit.Decision, 1)
	h.execute = func(_ string, c *gin.Context) {
		<-release
		result <- checkSelectedAccountModeration(c, 202)
		c.JSON(http.StatusForbidden, gin.H{"error": "blocked"})
	}
	r := gin.New()
	r.Use(func(c *gin.Context) {
		group := int64(7)
		c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 9, UserID: 11, GroupID: &group, Group: &service.Group{ID: group, Platform: service.PlatformOpenAI, AllowImageGeneration: true}})
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 11})
		c.Next()
	}, GatewayRequestFields(a))
	const path = "/v1/images/generations/async"
	r.POST(path, h.Submit)
	const raw = `{"model":"gpt-image-1","prompt":"risky-secret"}`
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	close(release)
	require.Equal(t, http.StatusAccepted, rec.Code)
	select {
	case d := <-result:
		require.NotNil(t, d)
		require.Equal(t, securityaudit.DecisionBlock, d.Kind)
	case <-time.After(3 * time.Second):
		t.Fatal("未收到后台审核结果")
	}
	require.Eventually(t, func() bool {
		inputs, shots, drops := a.Counts()
		return inputs == 1 && shots == 1 && drops == 0
	}, 3*time.Second, 10*time.Millisecond)
	require.NoError(t, a.Shutdown(t.Context()))
	rows := gatewayArchiveRows(t, dir)
	require.Len(t, rows, 1)
	require.True(t, rows[0].Get("blocked").Bool())
	require.Equal(t, raw, gatewayArchiveRows(t, filepath.Join(dir, "blocked"))[0].Get("body").Str)
}

// 预检和压缩不能吞掉真实提问，拦截仍有快照，合成路由在选中 Grok 后补齐会话。
func TestGatewayRequestArchiveNonChatAndComposite(t *testing.T) {
	a, dir := newGatewayArchiveFixture(t)
	r := gin.New()
	apiKey := &service.APIKey{ID: 9, UserID: 11, Group: &service.Group{Platform: service.PlatformComposite}}
	subject := middleware.AuthSubject{UserID: 11}
	r.Use(func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyAPIKey), apiKey)
		c.Set(string(middleware.ContextKeyUser), subject)
		c.Next()
	}, GatewayRequestFields(a))
	const raw = `{"input":[{"role":"user","content":"A"},{"role":"assistant","content":"B"},{"role":"user","content":"C"}]}`
	r.POST("/*path", func(c *gin.Context) {
		c.Request = c.Request.WithContext(service.WithResolvedTargetPlatform(c.Request.Context(), service.PlatformGrok))
		var coord *securityaudit.Coordinator
		if strings.HasSuffix(c.Request.URL.Path, "/input_tokens") {
			coord = securityaudit.NewCoordinator(nil, stubBlockingPromptEngine{})
		}
		runSecurityAudit(c, nil, coord, nil, apiKey, subject, service.ContentModerationProtocolOpenAIResponses, "client", []byte(raw), "http")
	})
	for _, path := range []string{"/v1/messages/count_tokens", "/v1/responses/input_tokens", "/v1beta/models/gemini:countTokens", "/v1beta/cachedContents", "/v1/responses/compact", "/v1/responses"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(raw))
		req.Header.Set("X-Grok-Conv-Id", "grok")
		r.ServeHTTP(httptest.NewRecorder(), req)
	}
	require.NoError(t, a.Shutdown(t.Context()))
	rows := gatewayArchiveRows(t, dir)
	require.Len(t, rows, 1)
	require.Equal(t, "grok", rows[0].Get("session_id").Str)
	require.Equal(t, EndpointResponses, rows[0].Get("endpoint").Str)
	require.Equal(t, "C", rows[0].Get("input.1").Str)
	require.Len(t, gatewayArchiveRows(t, filepath.Join(dir, "blocked")), 1)
}

// 首帧审核直接关闭连接时不会调用 AfterTurn，仍要保留未裁掉首尾空白的原始帧。
func TestGatewayRequestArchiveWSFirstBlock(t *testing.T) {
	a, dir := newGatewayArchiveFixture(t)
	h := &OpenAIGatewayHandler{
		gatewayService:           &service.OpenAIGatewayService{},
		billingCacheService:      &service.BillingCacheService{},
		apiKeyService:            &service.APIKeyService{},
		securityAuditCoordinator: securityaudit.NewCoordinator(nil, blockingHandlerPromptEngine()),
		concurrencyHelper:        NewConcurrencyHelper(service.NewConcurrencyService(&concurrencyCacheMock{}), SSEPingFormatNone, time.Second),
	}
	r := gin.New()
	r.Use(securityAuditMediaTestMiddleware, GatewayRequestFields(a))
	r.GET("/v1/responses", h.ResponsesWebSocket)
	srv := httptest.NewServer(r)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, _, err := ws.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/responses", nil)
	require.NoError(t, err)
	defer func() { _ = conn.CloseNow() }()
	const frame = " " + `{"type":"response.create","model":"gpt-5.5","input":"question"}` + "\n"
	require.NoError(t, conn.Write(ctx, ws.MessageText, []byte(frame)))
	_, message, err := conn.Read(ctx)
	if err == nil {
		require.Contains(t, string(message), securityaudit.ErrorCodeBlocked)
	} else {
		require.Equal(t, ws.StatusPolicyViolation, ws.CloseStatus(err))
	}
	_ = conn.CloseNow()
	require.Eventually(t, func() bool {
		in, shots, dropped := a.Counts()
		return in == 1 && shots == 1 && dropped == 0
	}, 3*time.Second, 10*time.Millisecond)
	require.NoError(t, a.Shutdown(t.Context()))
	rows := gatewayArchiveRows(t, filepath.Join(dir, "blocked"))
	require.Len(t, rows, 1)
	require.Equal(t, frame, rows[0].Get("body").Str)
}
