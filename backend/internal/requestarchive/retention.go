package requestarchive

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	cleanupPageSize = 8                      // 每页最多检查的目录项数，包含跳过的非归档文件。
	cleanupInterval = 20 * time.Millisecond  // 每页之间至少留出此间隔，不补发暂停期间的额度。
	cleanupBackoff  = 250 * time.Millisecond // 写入积压时的复查间隔。
	cleanupRetry    = 5 * time.Minute        // 文件系统操作失败后的重试间隔。
)

// retentionCleaner 只访问过期目录，不接触写入器的压缩缓冲和会话历史。
type retentionCleaner struct {
	root *os.Root    // 与写入器共享私有目录句柄；结束后由写入器统一关闭。
	busy func() bool // 在每页开始前判断是否需要让出磁盘。
}

// 清理侧只尝试短暂读取已有计数，不给请求侧增加负载采样或磁盘等待。
func (a *Archive) cleanupBusy() bool {
	if !a.mu.TryLock() {
		return true
	}
	defer a.mu.Unlock()
	// 已入队一整批，或包含审核中大帧的在途预算吃紧时，优先排空写入。
	return a.closed || len(a.queue) >= batchSize || a.slots >= normalSlots/4 || a.bytes >= normalBytes/2
}

// 在写入批次之间发布保留边界，过期文件不再被写入，清理再慢也不能阻塞写入。
func (w *writer) scheduleCleanup(now time.Time, requests chan<- string) {
	cutoff := now.AddDate(0, 0, 1-w.retention).Format(time.DateOnly)
	if cutoff == w.cutoff {
		return
	}
	select {
	case requests <- cutoff:
		w.cutoff = cutoff
	default:
		// 前次清理跨日且已有待处理日期，下一次时钟检查再试。
	}
}

// 串行处理启动和跨日清理，失败时退避；关闭时取消等待，不等整个目录清完。
func (c retentionCleaner) run(ctx context.Context, requests <-chan string) {
	var retry <-chan time.Time
	var cutoff string
	for {
		select {
		case <-ctx.Done():
			return
		case cutoff = <-requests:
		case <-retry:
		}
		retry = nil
		if err := c.cleanup(ctx, cutoff); err != nil && ctx.Err() == nil {
			slog.Warn("request_archive: retention cleanup failed", "error", err, "retry_in", cleanupRetry)
			retry = time.After(cleanupRetry)
		}
	}
}

// 用同一节奏扫描普通和拦截目录，保留符号链接、非日期目录和未知文件。
func (c retentionCleaner) cleanup(ctx context.Context, cutoff string) error {
	var result error
	for _, base := range []string{".", "blocked"} {
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := c.root.Lstat(base)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return errors.New("invalid archive directory: " + base)
		}
		err = c.walk(ctx, base, func(d os.DirEntry) error {
			if !d.IsDir() || d.Name() >= cutoff {
				return nil
			}
			if _, err := time.Parse(time.DateOnly, d.Name()); err != nil {
				return nil
			}
			return c.removeExpired(ctx, filepath.Join(base, d.Name()))
		})
		result = errors.Join(result, err)
	}
	return result
}

// 仅移除本功能生成的用户文件；遇到其他数据或删除失败时保留日期目录。
func (c retentionCleaner) removeExpired(ctx context.Context, dir string) error {
	empty := true
	err := c.walk(ctx, dir, func(f os.DirEntry) error {
		id, ok := strings.CutSuffix(f.Name(), extension)
		n, err := strconv.ParseInt(id, 10, 64)
		if !ok || err != nil || n <= 0 || strconv.FormatInt(n, 10) != id || !f.Type().IsRegular() {
			empty = false
			return nil
		}
		return c.root.Remove(filepath.Join(dir, f.Name()))
	})
	if err != nil || !empty {
		return err
	}
	return c.root.Remove(dir)
}

// 按页读目录，单页最多删除 cleanupPageSize 个文件，不按目录大小分配内存或积累错误。
func (c retentionCleaner) walk(ctx context.Context, dir string, visit func(os.DirEntry) error) (result error) {
	f, err := c.root.Open(dir)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, f.Close()) }()
	timer := time.NewTimer(cleanupInterval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
		if c.busy() {
			timer.Reset(cleanupBackoff)
			continue
		}
		entries, err := f.ReadDir(cleanupPageSize)
		for _, e := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			// 继续清理本批其他文件，只保留首个错误用于告警，避免错误总量与文件数一起增长。
			if visitErr := visit(e); visitErr != nil && result == nil {
				result = visitErr
			}
		}
		if errors.Is(err, io.EOF) {
			return result
		}
		if err != nil {
			return errors.Join(result, err)
		}
		timer.Reset(cleanupInterval)
	}
}
