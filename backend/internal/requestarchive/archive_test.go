package requestarchive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

// 只在隔离临时目录写合成内容，保证测试结束前回收写入任务。
func testArchive(t *testing.T, dir string) *Archive {
	t.Helper()
	a := New(&config.Config{RequestArchive: config.RequestArchiveConfig{Enabled: true, Directory: dir, RetentionDays: 7, ExcludeUserIDs: []int64{88, 88}}})
	require.NotNil(t, a)
	t.Cleanup(func() { require.NoError(t, a.Shutdown(context.Background())) })
	return a
}

// 从实际落盘的串联压缩帧检验逐行结果，允许一行超过扫描器默认长度。
func readLines(t *testing.T, path string) []line {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	dec, err := zstd.NewReader(bytes.NewReader(b))
	require.NoError(t, err)
	defer dec.Close()
	d := json.NewDecoder(dec)
	var result []line
	for {
		var item line
		err = d.Decode(&item)
		if errors.Is(err, io.EOF) {
			return result
		}
		require.NoError(t, err)
		result = append(result, item)
	}
}

// 排除用户在占位之前退出；倒序完成和重试不会改变客户端输入的先后次序。
func TestArchiveOrderingAndIsolation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	a := testArchive(t, dir)
	for _, id := range []int64{1, 2} {
		require.Nil(t, a.Begin(Metadata{UserID: 88, APIKeyID: id}, []byte("private")))
	}
	require.Nil(t, a.Begin(Metadata{}, nil))
	require.Empty(t, a.pending)
	m := Metadata{UserID: 17, APIKeyID: 2, RequestID: "same", SessionID: "thread"}
	full := []byte(`{"messages":[{"role":"user","content":"继续"},{"role":"assistant","content":"reply"},{"role":"user","content":"继续"}]}`)
	first, second := a.Begin(m, []byte(`{"messages":[{"role":"user","content":"继续"}]}`)), a.Begin(m, full)
	second.Finish("model", "anthropic_messages", true)
	second.Finish("model", "anthropic_messages", true)
	require.Zero(t, len(a.queue))
	first.Finish("model", "anthropic_messages", false)
	a.Begin(m, full).Finish("model", "anthropic_messages", false)
	for _, meta := range []Metadata{{UserID: 17, APIKeyID: 3, SessionID: "thread"}, {UserID: 17, APIKeyID: 2, SessionID: "another"}, {UserID: 18, APIKeyID: 2, SessionID: "thread"}} {
		a.Begin(meta, full).Finish("model", "anthropic_messages", false)
	}
	require.NoError(t, a.Shutdown(t.Context()))
	require.Nil(t, a.Begin(m, full))
	day := first.meta.Time.Format(time.DateOnly)
	path := filepath.Join(dir, day, "17.jsonl.zst")
	rows := readLines(t, path)
	require.Len(t, rows, 4)
	require.Equal(t, []string{"继续"}, rows[0].Input)
	require.False(t, rows[0].Blocked)
	require.Equal(t, []string{"继续"}, rows[1].Input)
	require.True(t, rows[1].Blocked)
	require.NotEqual(t, rows[0].RecordID, rows[1].RecordID)
	require.Len(t, rows[2].Input, 2)
	require.Len(t, rows[3].Input, 2)
	require.Len(t, readLines(t, filepath.Join(dir, day, "18.jsonl.zst"))[0].Input, 2)
	snapshots := readLines(t, filepath.Join(dir, "blocked", day, "17.jsonl.zst"))
	require.Len(t, snapshots, 1)
	require.Equal(t, string(full), snapshots[0].Body)
	require.Equal(t, rows[1].RecordID, snapshots[0].RecordID)
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	require.NoFileExists(t, filepath.Join(dir, day, "88.jsonl.zst"))
}

// 覆盖完整历史、增量续传、分叉、上下文压缩、无会话和协议特有的工具结果。
func TestArchiveInputContracts(t *testing.T) {
	now := time.Date(2026, 12, 20, 23, 59, 0, 0, time.Local)
	var h history
	msg := func(protocol, body, id string) []string {
		return h.delta(&Ticket{key: session{1, 2, id}, meta: Metadata{Protocol: protocol, Time: now}, body: []byte(body)})
	}
	const claude = "anthropic_messages"
	const one = `{"messages":[{"role":"user","content":"A"}]}`
	const two = `{"messages":[{"role":"user","content":"A"},{"role":"assistant","content":"B"},{"role":"user","content":[{"type":"tool_result","content":"file"},{"type":"text","text":"C"}]}]}`
	require.Equal(t, []string{"A"}, msg(claude, one, "s"))
	now = now.Add(2 * time.Minute)
	require.Equal(t, []string{"C"}, msg(claude, two, "s"))
	require.Empty(t, msg(claude, two, "s"))
	require.Equal(t, []string{"C"}, msg(claude, strings.Replace(two, "\"B\"", "\"different\"", 1), "s"))
	require.Equal(t, []string{"D"}, msg(claude, strings.Replace(two, `"C"`, `"D"`, 1), "s"))
	require.Equal(t, []string{"A"}, msg(claude, one, "s"))
	require.Equal(t, []string{"A"}, msg(claude, one, "s"))
	require.Empty(t, msg(claude, `{"messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"AI"},{"role":"user","content":[{"type":"tool_result","content":"secret"}]}]}`, "s"))
	require.Equal(t, []string{"C"}, msg(claude, two, ""))
	require.Equal(t, []string{"C"}, msg(claude, two, ""))
	now = now.Add(historyTTL)
	require.Equal(t, []string{"A", "C"}, msg(claude, two, "s"))
	require.Equal(t, []string{"line 1\n  line 2 "}, msg("openai_chat_completions", `{"messages":[{"role":"system","content":"sys"},{"role":"developer","content":"policy"},{"role":"user","content":"line 1\n  line 2 "}]}`, "chat"))
	require.Equal(t, []string{"继续"}, msg("openai_responses", `{"input":"继续"}`, "ws"))
	for range 2 {
		require.Equal(t, []string{"继续"}, msg("openai_responses", `{"previous_response_id":"resp","input":[{"type":"function_call_output","output":"file"},{"role":"user","content":[{"type":"input_text","text":"继续"}]}]}`, "ws"))
	}
	require.Equal(t, []string{"U"}, msg("gemini", `{"contents":[{"role":"model","parts":[{"text":"AI"}]},{"role":"user","parts":[{"functionResponse":{"text":"tool"}},{"thought":true,"text":"skip"},{"text":"U"}]}]}`, "g"))
	require.Empty(t, msg("openai_responses", `{"input":[{"type":"function_call_output","output":"never"}]}`, "ws"))
	require.Empty(t, msg("openai_responses", `{"input":[]}`, "ws"))
	for _, id := range []string{"", "ws"} {
		require.Equal(t, []string{"new"}, msg("openai_responses", `{"previous_response_id":"resp","input":[{"role":"user","content":"new"},{"type":"function_call_output","output":"tool"}]}`, id))
	}
	require.Empty(t, msg("unknown", `{"input":"not allowed"}`, "ws"))
}

// 模拟消费者完全停滞，分别耗尽名额和字节；拦截仍能使用预留区。
func TestArchiveBackpressure(t *testing.T) {
	a := &Archive{queue: make(chan *Ticket, normalSlots+reservedSlots), done: make(chan struct{})}
	m := Metadata{UserID: 1, APIKeyID: 3}
	raw := []byte(`{"input":"x"}`)
	for range normalSlots {
		a.Begin(m, raw).Finish("m", "openai_responses", false)
	}
	a.Begin(m, raw).Finish("m", "openai_responses", false)
	a.Begin(m, raw).Finish("m", "openai_responses", true)
	require.Equal(t, normalSlots+1, len(a.queue))
	require.EqualValues(t, 1, a.dropped.Load())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, a.Shutdown(ctx), context.Canceled)
	b := &Archive{bytes: normalBytes, queue: make(chan *Ticket, normalSlots+reservedSlots)}
	b.Begin(m, raw).Finish("m", "openai_responses", false)
	b.Begin(m, raw).Finish("m", "openai_responses", true)
	require.EqualValues(t, 1, b.dropped.Load())
	require.True(t, (<-b.queue).meta.Blocked)
	b.bytes += reservedBytes
	b.Begin(m, raw).Finish("m", "openai_responses", true)
	require.EqualValues(t, 2, b.dropped.Load())
}

// 重启后继续追加独立的压缩帧，二进制快照保持原样，关闭时排空并发提交。
func TestArchiveRestartAndConcurrentFinish(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	m := Metadata{UserID: 1, APIKeyID: 2, SessionID: "s"}
	a := testArchive(t, dir)
	first := a.Begin(m, []byte{0xff, 0, 1})
	first.Finish("binary", "unknown", true)
	require.NoError(t, a.Shutdown(t.Context()))
	b := testArchive(t, dir)
	var wg sync.WaitGroup
	for range 24 {
		wg.Go(func() {
			ticket := b.Begin(m, []byte(`{"input":"hi"}`))
			ticket.Finish("model", "openai_responses", true)
		})
	}
	wg.Wait()
	require.NoError(t, b.Shutdown(t.Context()))
	inputs, snaps, drops := b.Counts()
	require.EqualValues(t, 24, inputs)
	require.EqualValues(t, 24, snaps)
	require.Zero(t, drops)
	rows := readLines(t, filepath.Join(dir, "blocked", first.meta.Time.Format(time.DateOnly), "1.jsonl.zst"))
	require.Len(t, rows, 25)
	require.Equal(t, []byte{0xff, 0, 1}, rows[0].Binary)
}

// 第八个自然日只清理本功能的过期文件，不触及同目录其他数据和链接目标。
func TestArchiveRetention(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	w, err := openWriter(dir, 7)
	require.NoError(t, err)
	defer w.close()
	for _, day := range []string{"2026-12-13", "2026-12-14"} {
		for _, base := range []string{"", "blocked"} {
			require.NoError(t, w.appendFrame(filepath.Join(base, day, "7.jsonl.zst"), []byte("ok\n")))
		}
	}
	keep := filepath.Join(dir, "2026-12-13", "other.log")
	require.NoError(t, os.WriteFile(keep, nil, 0600))
	require.NoError(t, os.Symlink(filepath.Dir(dir), filepath.Join(dir, "2025-01-01")))
	jobs := make(chan string, 1)
	w.scheduleCleanup(time.Date(2026, 12, 20, 0, 0, 0, 0, time.FixedZone("UTC+8", 8*3600)), jobs)
	cleaner := retentionCleaner{root: w.root, busy: func() bool { return false }}
	require.NoError(t, cleaner.cleanup(t.Context(), <-jobs))
	require.FileExists(t, keep)
	for _, base := range []string{"", "blocked"} {
		require.NoFileExists(t, filepath.Join(dir, base, "2026-12-13", "7.jsonl.zst"))
		require.FileExists(t, filepath.Join(dir, base, "2026-12-14", "7.jsonl.zst"))
	}
}

// 写入故障不能使后续全量请求误判为已保存，也不能接管非归档目录。
func TestArchiveWriteFailure(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	w, err := openWriter(dir, 7)
	require.NoError(t, err)
	defer w.close()
	a := &Archive{}
	ticket := &Ticket{meta: Metadata{Time: time.Date(2026, 12, 20, 0, 0, 0, 0, time.Local), UserID: 1, Protocol: "openai_chat_completions"}, key: session{1, 1, "s"}, body: []byte(`{"messages":[{"role":"user","content":"A"},{"role":"assistant","content":"B"},{"role":"user","content":"C"}]}`)}
	badPath := filepath.Join(dir, "2026-12-20")
	require.NoError(t, os.WriteFile(badPath, nil, 0600))
	w.writeBatch([]*Ticket{ticket}, a)
	require.EqualValues(t, 1, a.dropped.Load())
	require.NoError(t, os.Remove(badPath))
	w.writeBatch([]*Ticket{ticket}, a)
	require.Equal(t, []string{"A", "C"}, readLines(t, filepath.Join(badPath, "1.jsonl.zst"))[0].Input)
	require.Nil(t, New(&config.Config{}))
	require.Nil(t, New(&config.Config{RequestArchive: config.RequestArchiveConfig{Enabled: true, Directory: filepath.Dir(dir), RetentionDays: 7}}))
}

// 进程在大帧中途退出后，新记录仍能与中断前的完整记录一起顺序解压。
func TestArchiveInterruptedFrame(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	name := "2026-12-20/3.jsonl.zst"
	w, err := openWriter(dir, 7)
	require.NoError(t, err)
	require.NoError(t, w.appendFrame(name, []byte("{\"input\":[\"first\"]}\n")))
	w.close()
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_APPEND, 0600)
	require.NoError(t, err)
	_, err = f.Write(bytes.Repeat([]byte("interrupted"), 8192))
	require.NoError(t, err)
	require.NoError(t, f.Close())
	restarted, err := openWriter(dir, 7)
	require.NoError(t, err)
	defer restarted.close()
	require.NoError(t, restarted.appendFrame(name, []byte("{\"input\":[\"last\"]}\n")))
	got := readLines(t, filepath.Join(dir, name))
	require.Len(t, got, 2)
	require.Equal(t, "first", got[0].Input[0])
	require.Equal(t, "last", got[1].Input[0])
}

// 隔离测量转发侧排序与移交成本，避免真实压缩和磁盘波动掩盖大正文复制回归。
func BenchmarkArchiveSubmit(b *testing.B) {
	for _, tc := range []struct {
		name string // 输入体积。
		size int    // 字节数。
	}{{"1KiB", 1 << 10}, {"1MiB", 1 << 20}, {"10MiB", 10 << 20}} {
		b.Run(tc.name, func(b *testing.B) {
			a := &Archive{queue: make(chan *Ticket, 1), pending: make(map[session][]*Ticket)}
			body := bytes.Repeat([]byte("x"), tc.size)
			meta := Metadata{UserID: 1, APIKeyID: 2, SessionID: "same"}
			b.ReportAllocs()
			for b.Loop() {
				a.Begin(meta, body).Finish("model", "openai_responses", false)
				// 每轮同步归还名额，测量完整移交而不是过载丢弃的快路径。
				a.release([]*Ticket{<-a.queue})
			}
		})
	}
}

// 在途审核同样占用底层容量，预留区只能写拦截，不得绕过同会话的先来请求。
func TestArchiveInFlightBudget(t *testing.T) {
	a := &Archive{queue: make(chan *Ticket, normalSlots+reservedSlots), pending: make(map[session][]*Ticket)}
	raw := make([]byte, 1, 1<<20)
	m := Metadata{UserID: 1, APIKeyID: 2, SessionID: "same"}
	var tickets []*Ticket
	for range (normalBytes + reservedBytes) / cap(raw) {
		tkt := a.Begin(m, raw)
		require.NotNil(t, tkt)
		tickets = append(tickets, tkt)
	}
	require.Nil(t, a.Begin(m, raw))
	require.EqualValues(t, normalBytes+reservedBytes, a.bytes)
	last := tickets[len(tickets)-1]
	last.Finish("m", "openai_responses", true)
	require.Empty(t, a.queue)
	for _, ticket := range tickets[:len(tickets)-1] {
		ticket.Finish("m", "openai_responses", false)
	}
	require.Len(t, a.queue, normalBytes/cap(raw)+1)
	require.EqualValues(t, reservedBytes/cap(raw), a.dropped.Load())
	for range normalBytes / cap(raw) {
		require.False(t, (<-a.queue).meta.Blocked)
	}
	require.Same(t, last, <-a.queue)
}

// 关闭中的无会话请求不会写入已关闭队列，也不能静默丢弃。
func TestArchiveShutdownPending(t *testing.T) {
	a := testArchive(t, filepath.Join(t.TempDir(), "logs"))
	for _, sid := range []string{"", "same"} {
		ticket := a.Begin(Metadata{UserID: 1, APIKeyID: 1, SessionID: sid}, []byte("x"))
		defer ticket.Finish("m", "openai_responses", true)
	}
	require.NoError(t, a.Shutdown(t.Context()))
	require.EqualValues(t, 2, a.dropped.Load())
}
