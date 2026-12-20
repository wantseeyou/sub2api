package requestarchive

import (
	"bytes"
	"container/list"
	"strings"
	"time"
	"unsafe"

	"github.com/cespare/xxhash/v2"
	"github.com/tidwall/gjson"
)

const (
	maxSessions     = 4096
	maxFingerprints = 1 << 20
	historyTTL      = time.Hour
)

// history 只保存有界的用户消息指纹，绝不持有历史正文或其底层切片。
type history struct {
	bySession map[session]*list.Element // 指向最近使用队列。
	recent    list.List                 // 最近访问的会话位于队首。
	count     int                       // 缓存内指纹总数。
}

// prefix 保存某个会话上次已处理的用户输入序列。
type prefix struct {
	key     session   // 认证用户、Key 和会话的联合键。
	hashes  []uint64  // 按消息位置排列的指纹，重复文本可占多个位置。
	expires time.Time // 超时后不再根据旧序列省略输入。
}

// 从私有 LRU 取出消息前缀，唯一的 PushFront 写入点只存放 prefix 值。
func cachedPrefix(entry *list.Element) prefix {
	p, _ := entry.Value.(prefix)
	return p
}

// 仅接受协议定义的可见文本块，不递归进入工具输出、附件或思考内容。
func textParts(value gjson.Result) string {
	if value.Type == gjson.String {
		return value.Str
	}
	if value.IsObject() {
		return blockText(value)
	}
	var parts []string
	value.ForEach(func(_, part gjson.Result) bool {
		if text := blockText(part); text != "" {
			parts = append(parts, text)
		}
		return true
	})
	return strings.Join(parts, "\n")
}

// 通过文本块白名单排除工具结果，即使工具块也带有 text 字段。
func blockText(part gjson.Result) string {
	if part.Type == gjson.String {
		return part.Str
	}
	switch part.Get("type").Str {
	case "", "text", "input_text":
		if !part.Get("thought").Bool() {
			return part.Get("text").Str
		}
	}
	return ""
}

// 提取用户文本和最后一轮起点；不从 AI 文本、工具输出或系统字段推断意图。
func userMessages(t *Ticket) (texts []string, hashes []uint64, tail int, incremental bool) {
	path := "messages"
	switch t.meta.Protocol {
	case "openai_responses":
		path = "input"
	case "gemini":
		path = "contents"
	case "openai_images":
		path = "prompt"
	case "openai_chat_completions", "anthropic_messages":
	default:
		return nil, nil, 0, false
	}
	// 大请求常把几乎整个正文放在 input 中；GetBytes 会再复制该数组。
	// 只读视图仅用于本批次解析和同步编码，跨批次只留下数字指纹。
	src := bytes.TrimPrefix(t.body, []byte{0xef, 0xbb, 0xbf})
	root := gjson.Parse(unsafe.String(unsafe.SliceData(src), len(src)))
	var value gjson.Result
	root.ForEach(func(key, item gjson.Result) bool {
		switch key.Str {
		case path:
			value = item
		case "previous_response_id":
			incremental = path == "input" && item.Str != ""
		}
		return true
	})
	if value.Type == gjson.String && value.Str != "" {
		return []string{value.Str}, []uint64{xxhash.Sum64String(value.Str)}, 0, true
	}
	if !value.IsArray() {
		return nil, nil, 0, false
	}
	var contextHash uint64
	value.ForEach(func(_, msg gjson.Result) bool {
		role := msg.Get("role").Str
		if role == "system" || role == "developer" {
			return true
		}
		var text string
		switch {
		case path == "contents" && (role == "user" || role == ""):
			text = textParts(msg.Get("parts"))
		case role == "user":
			if kind := msg.Get("type").Str; kind == "" || kind == "message" {
				text = textParts(msg.Get("content"))
			}
		case path == "input" && role == "" && msg.Get("type").Str == "input_text":
			text = msg.Get("text").Str
		}
		if text == "" {
			// 工具结果可以与用户文本混排，只有模型回复才划分历史和新一轮。
			if role == "assistant" || role == "model" || (path == "input" && msg.Get("type").Str == "function_call") {
				tail = len(texts)
			}
			// 分叉时用户可能有相同追问，用前一段回复的指纹区分，不保存回复正文。
			if len(texts) > 0 && t.key.id != "" {
				contextHash = xxhash.Sum64String(msg.Raw)
			}
		} else {
			texts = append(texts, text)
			if t.key.id != "" {
				hashes = append(hashes, xxhash.Sum64String(text)^contextHash)
			}
			contextHash = 0
		}
		return true
	})
	return
}

// 按共同前缀提取新增消息。批次内先推进，落盘失败时由写入方撤销该会话的缓存。
func (h *history) delta(t *Ticket) []string {
	texts, hashes, tail, incremental := userMessages(t)
	if incremental {
		tail = 0
	}
	if len(texts) == 0 || tail == len(texts) {
		return nil
	}
	if t.key.id == "" {
		return texts[tail:]
	}
	var prev []uint64
	if el := h.bySession[t.key]; el != nil {
		old := cachedPrefix(el)
		if t.meta.Time.Before(old.expires) {
			prev = old.hashes
		}
		h.forget(t.key)
	}
	start := 0
	// 带 previous_response_id 的增量续传即使整段文本重复，也要保留本轮。
	if incremental {
		if len(prev)+len(hashes) <= maxFingerprints {
			hashes = append(prev, hashes...)
		}
	} else if len(texts) > 1 {
		for start < len(prev) && start < len(hashes) && hashes[start] == prev[start] {
			start++
		}
		// 旧历史被裁短或分叉时，不能把尾部同文的新一轮当作历史吞掉。
		if start == len(hashes) && len(prev) > start {
			start = tail
		}
	}
	if len(hashes) <= maxFingerprints {
		if h.bySession == nil {
			h.bySession = make(map[session]*list.Element)
		}
		for len(h.bySession) >= maxSessions || h.count+len(hashes) > maxFingerprints {
			h.forget(cachedPrefix(h.recent.Back()).key)
		}
		h.bySession[t.key] = h.recent.PushFront(prefix{t.key, hashes, t.meta.Time.Add(historyTTL)})
		h.count += len(hashes)
	}
	return texts[start:]
}

// 删除失效会话，写失败后允许少量重复，但不能把未写入的输入当成已保存。
func (h *history) forget(key session) {
	if el := h.bySession[key]; el != nil {
		h.count -= len(cachedPrefix(el).hashes)
		h.recent.Remove(el)
		delete(h.bySession, key)
	}
}
