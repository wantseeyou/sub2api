package requestarchive

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// 创建隔离的过期目录，每个文件对应一个合成用户。
func expiredFiles(t *testing.T, base string, count int) string {
	t.Helper()
	path := filepath.Join(base, "1999-12-01")
	require.NoError(t, os.MkdirAll(path, 0700))
	for id := 1; id <= count; id++ {
		require.NoError(t, os.WriteFile(filepath.Join(path, strconv.Itoa(id)+extension), nil, 0600))
	}
	return path
}

// 读回目录的实际剩余文件数，不依赖清理器自身的计数。
func remainingFiles(t *testing.T, dir string) int {
	t.Helper()
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	return len(files)
}

// 验证逐页限速、暂停期间不攒额度、恢复后继续扫描，并及时响应取消。
func TestArchiveCleanupRateAndPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "logs")
		w, err := openWriter(dir, 7)
		require.NoError(t, err)
		defer w.close()
		path := expiredFiles(t, dir, cleanupPageSize*3+1)
		var busy atomic.Bool
		c := retentionCleaner{root: w.root, busy: busy.Load}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan error, 1)
		go func() { result <- c.cleanup(ctx, "2000-01-01") }()
		synctest.Wait()
		// 根目录也分页；读完第一个用户页后还不能开始第二页。
		time.Sleep(2 * cleanupInterval)
		synctest.Wait()
		require.Equal(t, 2*cleanupPageSize+1, remainingFiles(t, path))
		busy.Store(true)
		time.Sleep(cleanupInterval + 2*cleanupBackoff)
		synctest.Wait()
		require.Equal(t, 2*cleanupPageSize+1, remainingFiles(t, path))
		busy.Store(false)
		time.Sleep(cleanupBackoff)
		synctest.Wait()
		require.Equal(t, cleanupPageSize+1, remainingFiles(t, path))
		cancel()
		require.ErrorIs(t, <-result, context.Canceled)
		require.Equal(t, cleanupPageSize+1, remainingFiles(t, path))
		require.NoError(t, c.cleanup(t.Context(), "2000-01-01"))
		require.NoDirExists(t, path)
	})
}

// 写入预算吃紧时不开始清理，写入仍正常排空，释放后自动恢复，关停不等下一页。
func TestArchiveCleanupIndependentOfWriter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "logs")
		a := testArchive(t, dir)
		path := expiredFiles(t, dir, cleanupPageSize*4)
		raw := make([]byte, 1, 1<<20)
		var pending []*Ticket
		for range normalBytes / 2 / cap(raw) {
			pending = append(pending, a.Begin(Metadata{UserID: 1, APIKeyID: 1}, raw))
		}
		time.Sleep(time.Second + 2*cleanupInterval)
		synctest.Wait()
		require.Equal(t, 4*cleanupPageSize, remainingFiles(t, path))
		submit := func() {
			a.Begin(Metadata{UserID: 2, APIKeyID: 2}, []byte(`{"input":"hi"}`)).Finish("m", "openai_responses", false)
			time.Sleep(flushInterval)
			synctest.Wait()
		}
		submit()
		n, _, d := a.Counts()
		require.EqualValues(t, 1, n)
		require.Zero(t, d)
		for _, ticket := range pending {
			ticket.Finish("", "", false)
		}
		time.Sleep(cleanupBackoff)
		synctest.Wait()
		require.Less(t, remainingFiles(t, path), 4*cleanupPageSize)
		submit()
		n, _, d = a.Counts()
		require.EqualValues(t, 2, n)
		require.Zero(t, d)
		before := remainingFiles(t, path)
		require.Positive(t, before)
		a.Begin(Metadata{UserID: 2, APIKeyID: 2}, []byte(`{"input":"final"}`)).Finish("m", "openai_responses", true)
		require.NoError(t, a.Shutdown(t.Context()))
		require.Equal(t, before, remainingFiles(t, path))
		n, shots, d := a.Counts()
		require.EqualValues(t, 3, n)
		require.EqualValues(t, 1, shots)
		require.Zero(t, d)
	})
}

// 一整批等待写入、大量在途请求和准入锁忙时都必须退让。
func TestArchiveCleanupPressure(t *testing.T) {
	a := &Archive{queue: make(chan *Ticket, batchSize)}
	require.False(t, a.cleanupBusy())
	a.mu.Lock()
	busy := a.cleanupBusy()
	a.mu.Unlock()
	require.True(t, busy)
	a.slots = normalSlots / 4
	require.True(t, a.cleanupBusy())
	a.slots = 0
	for range batchSize {
		a.queue <- &Ticket{}
	}
	require.True(t, a.cleanupBusy())
}

// 迟到的过期记录不能与删除并发重建旧文件；当天仍然可写。
func TestArchiveCleanupCutoff(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	w, err := openWriter(dir, 1)
	require.NoError(t, err)
	defer w.close()
	day := time.Date(2026, 12, 20, 0, 0, 0, 0, time.FixedZone("CST", 8*3600))
	jobs := make(chan string, 1)
	w.scheduleCleanup(day, jobs)
	require.Equal(t, "2026-12-20", <-jobs)
	w.scheduleCleanup(day.Add(time.Hour), jobs)
	require.Empty(t, jobs)
	a := &Archive{}
	for _, when := range []time.Time{day.Add(-time.Second), day} {
		tkt := &Ticket{meta: Metadata{UserID: 7, Time: when, Protocol: "openai_responses", Blocked: true}, body: []byte(`{"input":"test"}`)}
		w.writeBatch([]*Ticket{tkt}, a)
	}
	for _, base := range []string{"", "blocked"} {
		require.NoDirExists(t, filepath.Join(dir, base, "2026-12-19"))
		require.FileExists(t, filepath.Join(dir, base, "2026-12-20", "7"+extension))
	}
	inputs, shots, drops := a.Counts()
	require.EqualValues(t, 1, inputs)
	require.EqualValues(t, 1, shots)
	require.EqualValues(t, 1, drops)
}

// 遇到被替换成链接的拦截目录时不跟随，目录恢复后在退避期结束重新清理。
func TestArchiveCleanupRetryAndLinks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "logs")
		w, err := openWriter(dir, 7)
		require.NoError(t, err)
		defer w.close()
		original := expiredFiles(t, filepath.Join(dir, "unrelated"), 1)
		blocked := filepath.Join(dir, "blocked")
		require.NoError(t, os.Symlink("unrelated", blocked))
		cleaner := retentionCleaner{root: w.root, busy: func() bool { return false }}
		jobs := make(chan string, 1)
		jobs <- "2000-01-01"
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); cleaner.run(ctx, jobs) }()
		defer func() { cancel(); <-done }()
		time.Sleep(time.Second)
		synctest.Wait()
		require.Equal(t, 1, remainingFiles(t, original))
		require.NoError(t, os.Remove(blocked))
		path := expiredFiles(t, blocked, 1)
		for _, name := range []string{"0" + extension, "+2" + extension, "003" + extension, "other.log"} {
			require.NoError(t, os.WriteFile(filepath.Join(path, name), nil, 0600))
		}
		require.NoError(t, os.Symlink("1"+extension, filepath.Join(path, "4"+extension)))
		time.Sleep(cleanupRetry - time.Second)
		synctest.Wait()
		require.Equal(t, 6, remainingFiles(t, path))
		time.Sleep(time.Second)
		synctest.Wait()
		require.NoFileExists(t, filepath.Join(path, "1"+extension))
		require.Equal(t, 5, remainingFiles(t, path))
		require.Equal(t, 1, remainingFiles(t, original))
	})
}
