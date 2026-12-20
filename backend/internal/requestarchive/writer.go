package requestarchive

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
)

const extension = ".jsonl.zst"

// 标准 Zstd skippable frame，解压工具自动跳过 8 字节的已提交文件长度。
const commitHeader = "\x50\x2a\x4d\x18\x08\x00\x00\x00"
const commitSize = 16 // 8 字节帧头和 8 字节文件长度。

// line 是可独立查询的一行；快照按原始字节保真，不重新格式化客户端 JSON。
type line struct {
	Metadata          // 可关联到审计事件的字段。
	Input    []string `json:"input,omitempty"`       // 按出现顺序排列的新增用户消息。
	Body     string   `json:"body,omitempty"`        // UTF-8 原文，反解 JSON 字符串后保留空白和换行。
	Binary   []byte   `json:"body_base64,omitempty"` // 非 UTF-8 请求体使用无损 Base64。
}

// writer 由单个后台任务独占，压缩和磁盘故障不会持有请求锁。
type writer struct {
	root      *os.Root      // 写入和清理共用的私有根目录，两个任务都退出后再关闭。
	cutoff    string        // 已交付清理的日期边界，仅写入任务读写；更早的请求已过期。
	retention int           // 含当天的保留天数。
	encoder   *zstd.Encoder // 单线程快速压缩器，每批生成独立帧。
	lastError error         // 最近一次落盘错误，随丢弃计数限频输出。
	history   history       // 内存中只保留有限的会话指纹。
}

// 只允许接管空目录或已由本功能初始化的目录，避免错误路径触发清理。
func openWriter(dir string, days int) (*writer, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("private archive directory (0700) required")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	const marker = ".sub2api-request-archive"
	if _, err = root.Lstat(marker); errors.Is(err, fs.ErrNotExist) {
		var entries []fs.DirEntry
		entries, err = fs.ReadDir(root.FS(), ".")
		if err == nil && len(entries) > 0 {
			err = errors.New("unrecognized nonempty archive directory")
		}
		if err == nil {
			err = root.WriteFile(marker, nil, 0600)
		}
	}
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1), zstd.WithLowerEncoderMem(true))
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	return &writer{root: root, retention: days, encoder: enc}, nil
}

// 结束写入后释放本实例的文件描述符与压缩资源。
func (w *writer) close() {
	if err := errors.Join(w.encoder.Close(), w.root.Close()); err != nil {
		slog.Warn("request_archive: close failed", "error", err)
	}
}

// 将同一用户、日期、类型的多行合并，减少文件打开和压缩次数。
type fileBatch struct {
	data bytes.Buffer // 本批次中同一个文件的 JSONL。
	keys []session    // 用于计数和失败时撤销本批的去重状态。
}

// 先写拦截快照，普通日志即使无新增文本或写入失败也不得影响快照。
func (w *writer) writeBatch(batch []*Ticket, a *Archive) {
	snapshots := make(map[string]*fileBatch)
	inputs := make(map[string]*fileBatch)
	for _, t := range batch {
		day := t.meta.Time.Format(time.DateOnly)
		// 长流或异步任务可能跨过保留期；不能重建已交给清理任务的文件。
		if day < w.cutoff {
			a.dropped.Add(1)
			continue
		}
		name := filepath.Join(day, strconv.FormatInt(t.meta.UserID, 10)+extension)
		if t.meta.Blocked {
			l := line{Metadata: t.meta}
			if utf8.Valid(t.body) {
				l.Body = string(t.body)
			} else {
				l.Binary = t.body
			}
			w.add(snapshots, filepath.Join("blocked", name), l, t.key, a)
		}
		if t.meta.SnapshotOnly {
			continue
		}
		if input := w.history.delta(t); len(input) > 0 {
			w.add(inputs, name, line{Metadata: t.meta, Input: input}, t.key, a)
		}
	}
	w.flush(snapshots, true, a)
	w.flush(inputs, false, a)
}

// 独立编码每条记录，编码失败时不输出半行或在错误日志暴露内容。
func (w *writer) add(files map[string]*fileBatch, name string, l line, key session, a *Archive) {
	b := files[name]
	if b == nil {
		b = &fileBatch{}
		files[name] = b
	}
	enc := json.NewEncoder(&b.data)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(l); err != nil {
		w.history.forget(key)
		w.lastError = err
		a.dropped.Add(1)
		return
	}
	b.keys = append(b.keys, key)
}

// 每个目标文件每批只追加一次；失败不推进对应会话的已保存前缀。
func (w *writer) flush(files map[string]*fileBatch, blocked bool, a *Archive) {
	for name, b := range files {
		count := uint64(len(b.keys))
		if err := w.appendFrame(name, b.data.Bytes()); err != nil {
			a.dropped.Add(count)
			if !blocked {
				for _, k := range b.keys {
					w.history.forget(k)
				}
			}
			w.lastError = err
		} else if blocked {
			a.snapshots.Add(count)
		} else {
			a.inputs.Add(count)
		}
	}
}

// 使用独立完整的 Zstd 帧追加；短写时回退到原边界，保护之前的记录。
func (w *writer) appendFrame(name string, plain []byte) error {
	if len(plain) == 0 {
		return nil
	}
	dir := filepath.Dir(name)
	if err := w.root.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := w.root.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("unsafe archive subdirectory")
	}
	var size int64
	if info, err = w.root.Lstat(name); err == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return errors.New("unsafe archive file")
		}
		size = info.Size()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := w.root.OpenFile(name, os.O_CREATE|os.O_APPEND|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	if size > 0 {
		size, err = recoverTail(f, size)
		if err != nil {
			return errors.Join(err, f.Close())
		}
	}
	var buf []byte
	if size == 0 {
		// 初始边界允许在首批写入被中断后安全恢复，不截断无法辨认的旧文件。
		buf = binary.LittleEndian.AppendUint64([]byte(commitHeader), commitSize)
	}
	buf = w.encoder.EncodeAll(plain, buf)
	end := size + int64(len(buf)) + commitSize
	buf = binary.LittleEndian.AppendUint64(append(buf, commitHeader...), uint64(end))
	if _, err = f.Write(buf); err != nil {
		err = errors.Join(err, f.Truncate(size))
	}
	return errors.Join(err, f.Close())
}

// 正常追加只读取尾标；进程被中断时才向前找最后一个已提交块，避免坏尾部遮住后续记录。
func recoverTail(f *os.File, size int64) (int64, error) {
	header := []byte(commitHeader)
	end := size
	var footer [commitSize]byte
	buf := footer[:]
	for end >= commitSize {
		start := max(int64(0), end-int64(len(buf)))
		window := buf[:end-start]
		if _, err := f.ReadAt(window, start); err != nil {
			return size, err
		}
		for i := len(window) - commitSize; i >= 0; i-- {
			if window[i] != header[0] || !bytes.Equal(window[i:i+len(header)], header) {
				continue
			}
			pos := start + int64(i) + commitSize
			if binary.LittleEndian.Uint64(window[i+len(header):]) != uint64(pos) {
				continue
			}
			if pos == size {
				return size, nil
			}
			if err := f.Truncate(pos); err != nil {
				return size, err
			}
			slog.Warn("request_archive: recovered interrupted append", "discarded_bytes", size-pos)
			return pos, nil
		}
		if start == 0 {
			break
		}
		if len(buf) == commitSize {
			buf = make([]byte, 64<<10)
		}
		end = start + commitSize - 1
	}
	return size, errors.New("unrecognized archive boundary")
}
