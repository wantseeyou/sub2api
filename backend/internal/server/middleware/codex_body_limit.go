package middleware

import (
	"io"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/requestmodel"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// CodexRequestBodyLimit 限制 Codex 常规 Responses 请求，显式 /compact 和原生 V2 压缩只受部署硬上限约束。
// httpMaxBytes 仅约束 HTTP 的传输和解压大小，不改变 WS 的独立部署限制。
func CodexRequestBodyLimit(settings *service.SettingService, httpMaxBytes int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !isCodexResponsesRequest(c) {
			c.Next()
			return
		}

		req := c.Request
		if req.Method == http.MethodGet {
			// 同一条 WS 连接可以交替发送普通和压缩消息，读取每条消息时再判定。
			limit := settings.GetCodexMaxBodySizeBytes(req.Context())
			c.Request = req.WithContext(httputil.WithRequestBodyLimit(req.Context(), limit))
			c.Next()
			return
		}

		// V2 的触发项可能在正文末尾，必须允许先在网关硬上限内完成解压。
		if req.Header.Get("Content-Encoding") != "" {
			c.Request = req.WithContext(httputil.WithRequestBodyLimit(req.Context(), httpMaxBytes))
		}
		if !service.IsOpenAIResponsesCompactPath(c) {
			limit := settings.GetCodexMaxBodySizeBytes(req.Context())
			if err := checkCodexHTTPBody(c, limit, httpMaxBytes); err != nil {
				const component = "middleware.codex_body_limit"
				if !RejectRequestBodyReadError(c, component, err) {
					AbortWithRequestBodyReadFailure(c, component, err)
				}
				return
			}
		}
		c.Next()
	}
}

// 对可能超限的请求预读一次，复用网关内存预算，并把同一份正文交给后续准入检查。
func checkCodexHTTPBody(c *gin.Context, limit, httpMaxBytes int64) error {
	req := c.Request
	if httpMaxBytes > 0 && req.ContentLength > httpMaxBytes {
		return &http.MaxBytesError{Limit: httpMaxBytes}
	}
	if req.ContentLength >= 0 && req.ContentLength <= limit && req.Header.Get("Content-Encoding") == "" {
		req.Body = http.MaxBytesReader(c.Writer, req.Body, limit)
		return nil
	}

	// 外层网关已限制原始读体。分块传输没有 Content-Length，解压又会覆盖它，因此按实读字节计量。
	wire := &codexBodyReader{ReadCloser: req.Body}
	req.Body = wire
	body, err := httputil.ReadRequestBodyWithPrealloc(req)
	if err != nil {
		return err
	}
	if max(wire.bytesRead, int64(len(body))) > limit && !service.IsCodexCompactionV2Payload(requestmodel.TrimUTF8BOM(body), false) {
		return &http.MaxBytesError{Limit: limit}
	}
	requestmodel.ResetRequestBody(req, body)
	return nil
}

// codexBodyReader 保留压缩传输的真实大小，避免只按解码后的较小正文放行。
type codexBodyReader struct {
	io.ReadCloser       // 受网关硬上限保护的原始请求体。
	bytesRead     int64 // 本次请求在解码前已读取的字节数。
}

// 统计实际读取量，不额外缓冲传输内容。
func (r *codexBodyReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.bytesRead += int64(n)
	return n, err
}

// 根据专用路径或原始客户端标识识别 Codex 请求，不能按出站模型或改写后的 UA 判断。
func isCodexResponsesRequest(c *gin.Context) bool {
	path := strings.TrimRight(c.Request.URL.Path, "/")
	switch c.Request.Method {
	case http.MethodPost:
		path = strings.TrimSuffix(path, "/compact")
	case http.MethodGet:
		if !c.IsWebsocket() {
			return false
		}
	default:
		return false
	}
	switch path {
	case "/backend-api/codex/responses":
		return true
	case "/v1/responses", "/responses":
		return openai.IsCodexOfficialClientRequestStrict(c.Request.UserAgent()) ||
			openai.IsCodexOfficialClientOriginator(c.GetHeader("Originator"))
	default:
		return false
	}
}
