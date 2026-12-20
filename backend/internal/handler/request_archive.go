package handler

import (
	"strings"
	"sync"

	"github.com/Wei-Shaw/sub2api/internal/requestarchive"
	"github.com/Wei-Shaw/sub2api/internal/securityaudit"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

const archiveContextKey = "sub2api.request_archive"

// gatewayArchive 仅在已认证且未排除的请求内存在，不把 Gin 上下文交给写入线程。
type gatewayArchive struct {
	store    *requestarchive.Archive // 服务生命周期内共享的写入器。
	meta     requestarchive.Metadata // 同一连接固定的身份、入口和请求 ID。
	mu       sync.Mutex              // WS 终态回调可能与下一帧开始交错。
	ticket   *requestarchive.Ticket  // 当前客户端请求的占位，换上游时保留。
	turn     int                     // 上游尝试内的轮次，HTTP 固定为零。
	model    string                  // 客户端模型，可能由上一帧继承。
	protocol string                  // 仅对实际进入网关审核入口的请求归档。
	blocked  bool                    // 实际审核拦截，不根据 HTTP 错误码推断。
}

// GatewayRequestFields 复用现有字段检查的解压结果；关闭归档时不安装观察者。
func GatewayRequestFields(store *requestarchive.Archive) gin.HandlerFunc {
	if store == nil {
		return middleware.RejectConflictingRequestFields()
	}
	return middleware.CheckGatewayFields(func(c *gin.Context, body []byte) {
		subject, ok := middleware.GetAuthSubjectFromContext(c)
		if !ok || !store.Accept(subject.UserID) {
			c.Next()
			return
		}
		key, ok := middleware.GetAPIKeyFromContext(c)
		if !ok || key == nil || key.ID <= 0 {
			c.Next()
			return
		}
		path, endpoint := strings.TrimSuffix(c.Request.URL.Path, "/"), GetInboundEndpoint(c)
		// 预估用量、压缩上下文和写缓存都不是提问；不能提前消耗后续真实请求的增量。
		snapshotOnly := strings.HasSuffix(path, "/count_tokens") || strings.HasSuffix(path, "/input_tokens") ||
			strings.HasSuffix(path, ":countTokens") || endpoint == EndpointGeminiCachedContents || endpoint == EndpointResponsesCompact
		a := &gatewayArchive{store: store, meta: requestarchive.Metadata{
			SnapshotOnly: snapshotOnly,
			UserID:       subject.UserID, APIKeyID: key.ID, SessionID: service.ExtractClientSessionID(c),
			RequestID: contentModerationRequestID(c.Request.Context()), Endpoint: endpoint,
		}}
		c.Set(archiveContextKey, a)
		if len(body) > 0 {
			a.start(0, body)
		}
		// 兜住所有提前返回、延迟拦截和连接异常关闭；已完成的轮次不会重复提交。
		defer func() {
			// 异步图片任务已接管时，最终判定要等后台选定账号。
			if currentArchive(c) == a {
				a.finish(0)
			}
		}()
		c.Next()
	})
}

// 从请求获得归档句柄；关闭和排除用户都没有句柄。
func currentArchive(c *gin.Context) *gatewayArchive {
	v, _ := c.Get(archiveContextKey)
	a, _ := v.(*gatewayArchive)
	return a
}

// 只有新的客户端输入能分配新记录；内部重试和重放继续使用当前记录。
func (a *gatewayArchive) start(turn int, raw []byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.submit()
	a.ticket = a.store.Begin(a.meta, raw)
	a.turn = turn
}

// 记录原网关的决定，不触发额外审核。未进入审核的格式错误等请求不留正文。
func (a *gatewayArchive) decision(c *gin.Context, model, protocol string, d *securityaudit.Decision) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.protocol == "" {
		if a.meta.SessionID == "" && c.GetHeader("X-Grok-Conv-Id") != "" {
			a.ticket.BindSession(service.ExtractClientSessionID(c))
		}
		a.model, a.protocol = model, protocol
	}
	if d != nil && d.Kind == securityaudit.DecisionBlock {
		a.blocked = true
	}
}

// 延迟审核或换号重审命中后，仅更新当前客户端轮次。
func markArchiveBlocked(c *gin.Context) {
	if a := currentArchive(c); a != nil {
		a.mu.Lock()
		a.blocked = true
		a.mu.Unlock()
	}
}

// 故障切换的首轮仍对应同一个客户端帧，只重映射回调的轮号。
func (a *gatewayArchive) remapRetry() {
	a.mu.Lock()
	a.turn = 1
	a.mu.Unlock()
}

// 成功终态及时释放大帧，迟到的上一轮回调不能提交下一轮。
func (a *gatewayArchive) finish(turn int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if turn == 0 || a.turn == turn {
		a.submit()
	}
}

// 在轮次锁内移交不可变切片；每次提交后清除原文和审核状态。
func (a *gatewayArchive) submit() {
	a.ticket.Finish(a.model, a.protocol, a.blocked)
	a.ticket = nil
	a.protocol, a.model, a.blocked = "", "", false
}
