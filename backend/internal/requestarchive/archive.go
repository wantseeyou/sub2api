// Package requestarchive 将客户端输入和拦截快照旁路写入本地私有目录。
package requestarchive

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/google/uuid"
)

const (
	normalSlots   = 1024
	reservedSlots = 64
	normalBytes   = 128 << 20
	reservedBytes = 64 << 20
	batchSize     = 64
	batchBytes    = 8 << 20
	flushInterval = 25 * time.Millisecond
)

// Metadata 是单个 HTTP 请求或 WebSocket 轮次的关联字段，不含认证凭据。
type Metadata struct {
	SnapshotOnly bool      `json:"-"`          // 计数和缓存等非提问入口仅在拦截时保留快照。
	Time         time.Time `json:"time"`       // 按服务时区记录的接收时间。
	RecordID     string    `json:"record_id"`  // 服务端为本轮生成，输入和快照共用。
	UserID       int64     `json:"user_id"`    // 已认证的站内用户 ID。
	APIKeyID     int64     `json:"api_key_id"` // 数字 ID，绝不传入密钥。
	SessionID    string    `json:"session_id"` // 显式客户端会话 ID，缺失时留空。
	RequestID    string    `json:"request_id"` // 同现有审计标识，可能跨轮复用。
	Endpoint     string    `json:"endpoint"`   // 客户端入口，不含查询串。
	Model        string    `json:"model"`      // 客户端请求的模型。
	Protocol     string    `json:"protocol"`   // 标识正文中的消息格式。
	Blocked      bool      `json:"blocked"`    // 仅记录审计实际拦截。
}

// session 将相同客户端标识隔离到认证主体和 Key。
type session struct {
	user int64  // 站内用户 ID。
	key  int64  // API Key ID。
	id   string // 显式会话 ID。
}

// Ticket 按接收顺序持有一份只读正文引用，直到写入或取消。
type Ticket struct {
	a        *Archive // 所属归档器。
	meta     Metadata // 该轮独立的值副本。
	key      session  // 排序与历史比对共用的隔离键。
	reserved bool     // 占用了预留区时，只有最终拦截才允许写入。
	finished bool     // 由归档锁保护，内部重试不得重复入队。
	body     []byte   // 已计入归档独立预算的只读原文。
}

// Archive 在请求侧仅管理有界的名额与顺序，后台单写者处理数据，过期目录独立限速清理。
type Archive struct {
	excluded  map[int64]bool        // 启动后只读，按用户而非 Key 排除。
	mu        sync.Mutex            // 仅保护准入、会话顺序及关闭，不跨 I/O 或压缩。
	closed    bool                  // 关闭后不再接收新记录。
	slots     int                   // 含尚未完成审核及正在写入的记录。
	bytes     int64                 // 待审核、排队和写入中的底层缓冲总容量，单位字节。
	unbound   int                   // 没有会话且仍在审核的请求数，关闭时同样统计丢弃。
	pending   map[session][]*Ticket // 尚未按接收顺序交付的同会话请求。
	queue     chan *Ticket          // 容量覆盖全部名额，提交不等待消费者。
	done      chan struct{}         // 收尾和文件关闭完成信号。
	dropped   atomic.Uint64         // 过载或落盘失败导致的丢弃次数。
	inputs    atomic.Uint64         // 成功写入的增量记录数。
	snapshots atomic.Uint64         // 成功写入的拦截快照数。
}

// New 随服务启动创建私有归档器；关闭或无法安全打开目录时返回 nil，不阻止启动。
func New(cfg *config.Config) *Archive {
	c := cfg.RequestArchive
	if !c.Enabled {
		return nil
	}
	w, err := openWriter(c.Directory, c.RetentionDays)
	if err != nil {
		slog.Warn("request_archive: disabled", "error", err)
		return nil
	}
	a := &Archive{
		excluded: make(map[int64]bool),
		pending:  make(map[session][]*Ticket),
		queue:    make(chan *Ticket, normalSlots+reservedSlots),
		done:     make(chan struct{}),
	}
	for _, id := range c.ExcludeUserIDs {
		a.excluded[id] = true
	}
	go a.run(w)
	return a
}

// Accept 在任何正文引用、元数据或去重状态建立之前排除未认证和禁存用户。
func (a *Archive) Accept(userID int64) bool { return a != nil && userID > 0 && !a.excluded[userID] }

// Begin 在保留解压原文前预占字节和名额，调用方不得改写底层缓冲，并须在结束时调用 Finish。
func (a *Archive) Begin(m Metadata, body []byte) *Ticket {
	if !a.Accept(m.UserID) || m.APIKeyID <= 0 || len(body) == 0 {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil
	}
	total := a.bytes + int64(cap(body))
	if a.slots >= normalSlots+reservedSlots || total > normalBytes+reservedBytes {
		a.dropped.Add(1)
		return nil
	}
	m.Time = timezone.Now()
	t := &Ticket{a: a, meta: m, key: session{m.UserID, m.APIKeyID, m.SessionID}, body: body,
		reserved: a.slots >= normalSlots || total > normalBytes}
	a.slots++
	a.bytes = total
	if t.key.id != "" {
		a.pending[t.key] = append(a.pending[t.key], t)
	} else {
		a.unbound++
	}
	return t
}

// BindSession 仅在合成路由确定后补齐原先无法识别的协议专有会话 ID。
func (t *Ticket) BindSession(id string) {
	if t == nil || id == "" {
		return
	}
	a := t.a
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || t.finished || t.key.id != "" {
		return
	}
	a.unbound--
	t.key.id = id
	t.meta.SessionID = id
	a.pending[t.key] = append(a.pending[t.key], t)
}

// Finish 移交最终决定，空协议表示未进入审核，释放占位且不记录正文。
func (t *Ticket) Finish(model, protocol string, blocked bool) {
	if t == nil {
		return
	}
	a := t.a
	a.mu.Lock()
	defer a.mu.Unlock()
	if t.finished {
		return
	}
	t.finished = true
	if t.key.id == "" {
		a.unbound--
		if a.closed {
			a.discard(t)
			a.slots--
			return
		}
	}
	if a.closed {
		return
	}
	t.meta.Model, t.meta.Protocol, t.meta.Blocked = model, protocol, blocked
	if protocol == "" || (!blocked && t.meta.SnapshotOnly) {
		a.discard(t)
	} else if !blocked && t.reserved {
		a.dropped.Add(1)
		a.discard(t)
	}
	if t.key.id == "" {
		a.deliver(t)
		return
	}
	// 同一会话的短请求不得越过前面尚未判定的长请求；其他会话不受影响。
	p := a.pending[t.key]
	for len(p) > 0 && p[0].finished {
		a.deliver(p[0])
		p[0] = nil
		p = p[1:]
	}
	if len(p) == 0 {
		delete(a.pending, t.key)
	} else {
		a.pending[t.key] = p
	}
}

// 取消或过载时立即归还字节，名额要等前序请求判定后再释放以限制占位数量。
func (a *Archive) discard(t *Ticket) {
	a.bytes -= int64(cap(t.body))
	t.body = nil
}

// 在持锁且已预留名额时移交记录；取消或丢弃的请求不进入写队列。
func (a *Archive) deliver(t *Ticket) {
	if t.body == nil {
		a.slots--
		return
	}
	a.queue <- t
}

// Counts 返回成功写入的增量行、快照行和丢弃次数，便于核验归档完整性。
func (a *Archive) Counts() (inputs, snapshots, dropped uint64) {
	return a.inputs.Load(), a.snapshots.Load(), a.dropped.Load()
}

// Shutdown 停止接收并限时排空已提交记录；超时仅影响归档。
func (a *Archive) Shutdown(ctx context.Context) error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	if !a.closed {
		a.closed = true
		a.dropped.Add(uint64(a.unbound))
		for _, p := range a.pending {
			for _, t := range p {
				if !t.finished {
					a.dropped.Add(1)
					a.discard(t)
				}
				a.deliver(t)
			}
		}
		a.pending = nil
		close(a.queue)
	}
	a.mu.Unlock()
	select {
	case <-a.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// 单写者按小批量压缩，所有告警也留在后台，避免在转发线程同步写系统日志。
func (a *Archive) run(w *writer) {
	defer close(a.done)
	defer w.close()
	// 关停时先排空写入，再取消清理并等它释放目录句柄，避免与根目录关闭竞争。
	ctx, cancel := context.WithCancel(context.Background())
	requests := make(chan string, 1)
	var cleaner sync.WaitGroup
	cleaner.Go(func() {
		retentionCleaner{root: w.root, busy: a.cleanupBusy}.run(ctx, requests)
	})
	defer func() {
		cancel()
		cleaner.Wait()
	}()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var last uint64
	// 聚合故障，磁盘满时也不为每个请求打日志。
	report := func() {
		if n := a.dropped.Load(); n != last {
			slog.Warn("request_archive: records dropped", "delta", n-last, "total", n, "write_error", w.lastError)
			last = n
			w.lastError = nil
		}
	}
	defer report()
	batch := make([]*Ticket, 0, batchSize)
	timer := time.NewTimer(flushInterval)
	timer.Stop()
	defer timer.Stop()
	var size int
	for {
		select {
		case <-tick.C:
			report()
			w.scheduleCleanup(timezone.Now(), requests)
			continue
		case t, ok := <-a.queue:
			if !ok {
				if len(batch) > 0 {
					w.writeBatch(batch, a)
					a.release(batch)
				}
				return
			}
			if len(batch) == 0 {
				timer.Reset(flushInterval)
			}
			t.meta.RecordID = uuid.NewString()
			batch = append(batch, t)
			size += len(t.body)
			// 只有后台等待凑批；拦截和大请求直接封帧，避免排队保活大切片。
			if !t.meta.Blocked && len(batch) < cap(batch) && size < batchBytes {
				continue
			}
			timer.Stop()
		case <-timer.C:
		}
		w.writeBatch(batch, a)
		a.release(batch)
		clear(batch)
		batch = batch[:0]
		size = 0
	}
}

// 仅在写入完毕后释放名额和字节，慢盘时已取出的批次仍受预算限制。
func (a *Archive) release(batch []*Ticket) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, t := range batch {
		a.discard(t)
	}
	a.slots -= len(batch)
}
