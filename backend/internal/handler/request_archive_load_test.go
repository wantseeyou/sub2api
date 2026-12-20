//go:build unit && archivebench && (darwin || linux)

package handler

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/requestarchive"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	ws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

// 用内存上游模拟固定的处理耗时。
type localArchiveUpstream struct {
	service.HTTPUpstream               // 未经测试的调用不得发送到真实网络
	stream               bool          // 模拟 SSE 或普通 JSON
	delay                time.Duration // 固定响应时间
}

// 消费实际转发正文并返回成功事件。
func (u localArchiveUpstream) Do(r *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	if _, err := io.Copy(io.Discard, r.Body); err != nil {
		return nil, err
	}
	time.Sleep(u.delay)
	body, ct := `{"id":"resp_ok","object":"response","status":"completed","model":"gpt-5.1","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`, "application/json"
	if u.stream {
		body, ct = openAIPassthroughKeepaliveSuccessSSE, "text/event-stream"
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {ct}}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// 模拟真正的多轮 WS 上游，连接始终在本机。
func newArchiveLoadGateway(t *testing.T, delay time.Duration, mode string) *OpenAIGatewayHandler {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := ws.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		conn.SetReadLimit(32 << 20)
		for i := 1; ; i++ {
			_, _, err = conn.Read(r.Context())
			if err != nil {
				return
			}
			time.Sleep(delay)
			if conn.Write(r.Context(), ws.MessageText, []byte(fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_%d","model":"gpt-5.1","usage":{"input_tokens":2,"output_tokens":1}}}`, i))) != nil {
				return
			}
		}
	}))
	t.Cleanup(up.Close)
	cfg := &config.Config{RunMode: config.RunModeSimple}
	cfg.Default.RateMultiplier = 1
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	wc := &cfg.Gateway.OpenAIWS
	wc.Enabled = true
	wc.APIKeyEnabled = true
	wc.ResponsesWebsocketsV2 = true
	wc.ModeRouterV2Enabled = true
	wc.DialTimeoutSeconds = 3
	wc.ReadTimeoutSeconds = 10
	wc.WriteTimeoutSeconds = 10
	account := service.Account{ID: 9901, Name: "test", Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true, Concurrency: 16, Credentials: map[string]any{"api_key": "test", "base_url": up.URL}, Extra: map[string]any{"openai_apikey_responses_websockets_v2_enabled": true, "openai_apikey_responses_websockets_v2_mode": service.OpenAIWSIngressModePassthrough}}
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	account.Extra["openai_passthrough"] = true
	gateway := service.NewOpenAIGatewayService(&openAIWSUsageHandlerAccountRepoStub{account: account}, &openAIWSUsageHandlerUsageLogRepoStub{}, nil, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, billing, localArchiveUpstream{stream: mode == "sse", delay: delay}, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
	acquire := func(context.Context, int64, int, string) (bool, error) { return true, nil }
	cache := &concurrencyCacheMock{acquireUserSlotFn: acquire, acquireAccountSlotFn: acquire}
	if mode != "ws" {
		return NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(cache), billing, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
	}
	return &OpenAIGatewayHandler{cfg: cfg, gatewayService: gateway, billingCacheService: billing, apiKeyService: &service.APIKeyService{}, concurrencyHelper: NewConcurrencyHelper(service.NewConcurrencyService(cache), SSEPingFormatNone, time.Second)}
}

// 采集进程 CPU 和峰值常驻内存。
func archiveLoadResource(t *testing.T) (float64, int64) {
	t.Helper()
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		t.Fatal(err)
	}
	// Darwin 用字节报告峰值，Linux 用 KiB。
	if runtime.GOOS == "linux" {
		ru.Maxrss *= 1024
	}
	return float64(ru.Utime.Nano()+ru.Stime.Nano()) / 1e9, ru.Maxrss
}

// 驱动现有 Responses 和 WS 处理器，记录端到端响应耗时。
func TestArchiveLocalLoad(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mode := os.Getenv("MODE")
	if mode == "" {
		t.Skip("用 MODE=http|sse|ws、BYTES 和 ARCHIVE=on|off 选择负载")
	}
	require.Contains(t, []string{"http", "sse", "ws"}, mode)
	require.Contains(t, []string{"on", "off"}, os.Getenv("ARCHIVE"))
	size, err := strconv.Atoi(os.Getenv("BYTES"))
	require.NoError(t, err)
	require.Contains(t, []int{1 << 10, 1 << 20, 10 << 20}, size)
	const delay = 8 * time.Millisecond
	dur := 3 * time.Second
	expired := 0
	if val := os.Getenv("ARCHIVE_EXPIRED_FILES"); val != "" {
		require.Equal(t, "on", os.Getenv("ARCHIVE"))
		expired, err = strconv.Atoi(val)
		require.NoError(t, err)
		require.Contains(t, []int{0, 10000, 100000}, expired)
	}
	if val := os.Getenv("ARCHIVE_DURATION"); val != "" {
		dur, err = time.ParseDuration(val)
		require.NoError(t, err)
		require.Positive(t, dur)
	}
	n := 2
	h := newArchiveLoadGateway(t, delay, mode)
	group := int64(3135)
	dir := filepath.Join(t.TempDir(), "archive")
	var paths []string
	if expired > 0 {
		paths = seedExpiredArchives(t, dir, expired)
	}
	started := time.Now()
	a := requestarchive.New(&config.Config{RequestArchive: config.RequestArchiveConfig{Enabled: os.Getenv("ARCHIVE") == "on", Directory: dir, RetentionDays: 7}})
	if os.Getenv("ARCHIVE") == "on" {
		require.NotNil(t, a)
		t.Cleanup(func() { require.NoError(t, a.Shutdown(context.Background())) })
	}
	r := gin.New()
	r.Use(middleware.RequestBodyLimit(32<<20), func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 99, GroupID: &group, Group: &service.Group{ID: group, Platform: service.PlatformOpenAI}, User: &service.User{ID: 100, Status: service.StatusActive}})
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 100, Concurrency: 16})
		c.Next()
	}, middleware.GroupModelAllowlist(), GatewayRequestFields(a))
	r.POST("/v1/responses", h.Responses)
	r.GET("/v1/responses", h.ResponsesWebSocket)
	var srv *httptest.Server
	if mode == "ws" {
		srv = httptest.NewServer(r)
		defer srv.Close()
	}
	prefix := fmt.Sprintf(`{"model":"gpt-5.1","stream":%t,"input":[{"role":"assistant","content":"`, mode == "sse")
	if mode == "ws" {
		prefix = `{"type":"response.create",` + prefix[1:]
	}
	suffix := `"},{"role":"user","content":"question 00000000"}]}`
	template := []byte(prefix + strings.Repeat("x", size-len(prefix)-len(suffix)) + suffix)
	ctx, cancel := context.WithTimeout(context.Background(), dur+10*time.Second)
	defer cancel()
	var wg, ready sync.WaitGroup
	wg.Add(n)
	ready.Add(n)
	start := make(chan struct{})
	var stop time.Time
	var failed, completed atomic.Int64
	pending := make([]int64, n)
	lat := make([][]int64, n)
	for i := range n {
		go func() {
			defer wg.Done()
			session := fmt.Sprintf("load-%d", i)
			var conn *ws.Conn
			if mode == "ws" {
				var err error
				conn, _, err = ws.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/responses", &ws.DialOptions{HTTPHeader: http.Header{"Session_id": {session}}})
				if err != nil {
					ready.Done()
					t.Error(err)
					return
				}
				defer func() { _ = conn.CloseNow() }()
			}
			ready.Done()
			<-start
			body := bytes.Clone(template)
			for j := 0; time.Now().Before(stop); j++ {
				// 尾部 8 位序号后还有引号、右花括号、右方括号和最外层右花括号。
				copy(body[len(body)-12:], fmt.Sprintf("%08d", j))
				before := time.Now()
				if mode == "ws" {
					if err := conn.Write(ctx, ws.MessageText, body); err != nil {
						t.Error(err)
						return
					}
					_, p, err := conn.Read(ctx)
					if err != nil || !bytes.Contains(p, []byte("response.completed")) {
						t.Errorf("ws: %v %.200s", err, p)
						failed.Add(1)
						return
					}
				} else {
					req := httptest.NewRequest("POST", "/v1/responses", bytes.NewReader(body))
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("session_id", session)
					w := httptest.NewRecorder()
					r.ServeHTTP(w, req)
					if w.Code != 200 || !strings.Contains(w.Body.String(), "completed") {
						t.Errorf("%d %.200s", w.Code, w.Body.String())
						failed.Add(1)
						return
					}
				}
				lat[i] = append(lat[i], time.Since(before).Nanoseconds())
				if a != nil {
					// 按已返回、未确认写入的请求数采样，观察清理时是否长时间积压。
					done := completed.Add(1)
					inputs, _, drops := a.Counts()
					pending[i] = max(pending[i], done-int64(inputs+drops))
				}
			}
		}()
	}
	ready.Wait()
	var cleaned <-chan time.Duration
	if expired > 0 {
		cleaned = watchArchiveCleanup(ctx, paths, started)
	}
	cpu0, _ := archiveLoadResource(t)
	begin := time.Now()
	stop = begin.Add(dur)
	close(start)
	wg.Wait()
	secs := time.Since(begin).Seconds()
	cpu, peak := archiveLoadResource(t)
	data := slices.Concat(lat...)
	require.NotEmpty(t, data)
	slices.Sort(data)
	fmt.Printf("RESULT %s %d %d %.2f %.3f %.3f %.2f %.1f %d\n", mode, size, len(data), float64(len(data))/secs, float64(data[len(data)*95/100])/1e6, float64(data[len(data)*99/100])/1e6, (cpu-cpu0)*100/secs, float64(peak)/(1<<20), failed.Load())

	if a != nil {
		var cleanupTime time.Duration
		if expired > 0 {
			select {
			case cleanupTime = <-cleaned:
			default:
				t.Fatal("转发结束时过期目录尚未清空，请检查限速或延长 ARCHIVE_DURATION")
			}
		}
		fmt.Printf("RETENTION %d %.3f %d\n", expired, cleanupTime.Seconds(), slices.Max(pending))
		require.NoError(t, a.Shutdown(ctx))
		inputs, shots, drops := a.Counts()
		rows := gatewayArchiveRows(t, dir)
		fmt.Printf("ARCHIVE %d %d %d %d\n", inputs, shots, drops, len(rows))
		require.EqualValues(t, len(data), inputs+drops)
		require.Zero(t, shots)
		require.Len(t, rows, int(inputs))
		ids := make(map[string]bool)
		next := make(map[string]int)
		for _, row := range rows {
			id := row.Get("record_id").Str
			require.NotEmpty(t, id)
			require.False(t, ids[id])
			ids[id] = true
			sid := row.Get("session_id").Str
			require.Len(t, row.Get("input").Array(), 1)
			text := row.Get("input.0").Str
			seq, parseErr := strconv.Atoi(strings.TrimPrefix(text, "question "))
			require.NoError(t, parseErr)
			require.Equal(t, fmt.Sprintf("question %08d", seq), text)
			require.GreaterOrEqual(t, seq, next[sid])
			if drops == 0 {
				require.Equal(t, next[sid], seq)
			}
			next[sid] = seq + 1
		}
		require.Len(t, next, n)
		require.Zero(t, drops, "归档丢弃")
	}
}

// 按真实目录结构创建过期文件，所有文件均在测试私有目录，建档不计入转发耗时。
func seedExpiredArchives(t *testing.T, dir string, count int) []string {
	t.Helper()
	cfg := &config.Config{RequestArchive: config.RequestArchiveConfig{Enabled: true, Directory: dir, RetentionDays: 7}}
	initStore := requestarchive.New(cfg)
	require.NotNil(t, initStore)
	require.NoError(t, initStore.Shutdown(t.Context()))
	const expired = "2000-01-01"
	paths := []string{filepath.Join(dir, expired), filepath.Join(dir, "blocked", expired)}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	require.NoError(t, err)
	defer func() { require.NoError(t, enc.Close()) }()
	for i, path := range paths {
		require.NoError(t, os.MkdirAll(path, 0700))
		line := "{\"input\":[\"sample\"]}\n"
		if i == 1 {
			line = "{\"blocked\":true,\"body\":\"{}\"}\n"
		}
		data := enc.EncodeAll([]byte(line), nil)
		for id := 1; id <= count/2; id++ {
			if err := os.WriteFile(filepath.Join(path, strconv.Itoa(id)+".jsonl.zst"), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	return paths
}

// 从目录消失时间判断整批清理完成，不在测量期间反复扫描大目录。
func watchArchiveCleanup(ctx context.Context, paths []string, started time.Time) <-chan time.Duration {
	done := make(chan time.Duration, 1)
	go func() {
		defer close(done)
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for len(paths) > 0 {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if _, err := os.Lstat(paths[0]); os.IsNotExist(err) {
					paths = paths[1:]
				}
			}
		}
		done <- time.Since(started)
	}()
	return done
}
