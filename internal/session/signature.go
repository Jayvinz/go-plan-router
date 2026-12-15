package session

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// 常见的图片与媒体块类型（OpenAI / Anthropic / Gemini）。
var imageTypes = map[string]bool{"image_url": true, "input_image": true, "image": true}
var audioTypes = map[string]bool{"input_audio": true, "audio": true}
var videoTypes = map[string]bool{"video": true, "video_url": true}

// SHA 取 sha256 的前 n 个十六进制字符。
func SHA(s string, n int) string {
	sum := sha256.Sum256([]byte(s))
	h := hex.EncodeToString(sum[:])
	if n > len(h) {
		n = len(h)
	}
	return h[:n]
}

// ChainStep 是前缀链的一步：H(k) = sha(H(k-1) + msg_k)，H(0) = ""。
//
// 用来把一个会话的“前缀”压成一个 32 字符的摘要：两条历史在长度 k 上的摘要
// 相同，当且仅当前 k 条消息逐条相同。这样重启后不需要把整段历史留住，也能
// 判断“这条请求是不是接着某个旧会话在说”。
func ChainStep(prev, item string) string {
	return SHA(prev+"\x1f"+item, 32)
}

func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
}

func asList(v any) []any {
	if l, ok := v.([]any); ok {
		return l
	}
	return nil
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// mediaDigest 对大对象（base64 data URL）只摘要首段 + 长度，保证稳定又便宜。
func mediaDigest(url string) string {
	if strings.HasPrefix(url, "data:") {
		head := url
		if len(head) > 4096 {
			head = head[:4096]
		}
		return SHA(fmt.Sprintf("%d:%s", len(url), head), 16)
	}
	return SHA(url, 16)
}

// MsgSignature 是单条消息的指纹。
//
// strip=true 用于**会话定键**（跨轮稳定）；strip=false 用于**缓存诊断**
// （必须看原始字节，否则上游明明 miss 了、诊断却说前缀没变）。
func MsgSignature(m map[string]any, strip bool) string {
	parts := []string{asString(m["role"])}
	switch c := m["content"].(type) {
	case string:
		parts = append(parts, Normalize(c, strip))
	case []any:
		for _, raw := range c {
			item, ok := raw.(map[string]any)
			if !ok {
				parts = append(parts, fmt.Sprintf("%v", raw))
				continue
			}
			typ := asString(item["type"])
			switch {
			case item["text"] != nil && !imageTypes[typ]:
				parts = append(parts, Normalize(asString(item["text"]), strip))
			case imageTypes[typ]:
				url := asString(item["url"])
				if iu, ok := item["image_url"].(map[string]any); ok {
					url = asString(iu["url"])
				} else if s, ok := item["image_url"].(string); ok && s != "" {
					url = s
				}
				parts = append(parts, "img:"+mediaDigest(url))
			case audioTypes[typ]:
				parts = append(parts, "aud:"+mediaDigest(truncate(jsonCompact(item), 4096)))
			case videoTypes[typ]:
				parts = append(parts, "vid:"+mediaDigest(truncate(jsonCompact(item), 4096)))
			default:
				parts = append(parts, "other:"+jsonCompact(item))
			}
		}
	case nil:
		// 没有 content：可能是纯 tool_calls 的 assistant 消息
	default:
		parts = append(parts, fmt.Sprintf("%v", c))
	}

	if tc := m["tool_calls"]; tc != nil {
		if l, ok := tc.([]any); !ok || len(l) > 0 {
			parts = append(parts, "tc:"+jsonCompact(tc))
		}
	}
	for _, k := range []string{"tool_call_id", "name"} {
		if v := m[k]; v != nil {
			parts = append(parts, fmt.Sprintf("%s=%v", k, v))
		}
	}
	return SHA(strings.Join(parts, "\x1f"), 24)
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// Modalities 是请求里出现的输入模态统计。
type Modalities struct {
	Count      int
	Labels     string
	AudioCount int
	VideoCount int
}

// ScanModalities 统计请求里出现的输入模态与图片数量。
func ScanModalities(messages []any) Modalities {
	mods := map[string]bool{"text": false, "image": false, "audio": false, "video": false}
	images, audio, video := 0, 0, 0
	for _, raw := range messages {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		switch c := m["content"].(type) {
		case string:
			if c != "" {
				mods["text"] = true
			}
			continue
		case []any:
			for _, iraw := range c {
				item, ok := iraw.(map[string]any)
				if !ok {
					continue
				}
				typ := asString(item["type"])
				switch {
				case imageTypes[typ] || strings.Contains(typ, "image"):
					images++
					mods["image"] = true
				case audioTypes[typ]:
					audio++
					mods["audio"] = true
				case videoTypes[typ]:
					video++
					mods["video"] = true
				case item["text"] != nil:
					mods["text"] = true
				case item["image_url"] != nil:
					images++
					mods["image"] = true
				}
			}
		}
		// 部分客户端把图片放在顶层 image_url
		if m["image_url"] != nil {
			images++
			mods["image"] = true
		}
	}
	var labels []string
	for _, k := range []string{"text", "image", "audio", "video"} {
		if mods[k] {
			labels = append(labels, k)
		}
	}
	label := strings.Join(labels, "+")
	if label == "" {
		label = "text"
	}
	return Modalities{Count: images, Labels: label, AudioCount: audio, VideoCount: video}
}

// ResponsesView 把 Responses 请求的 input 投影成 chat 形状的消息列表。
//
// 只为复用会话识别与缓存诊断 —— 它们都建立在“消息列表 + 逐条指纹”上，而
// responses 的 input 是一串 item。投影必须是确定性的：同一段对话历史每轮都要
// 得到同样指纹，否则会话 id 每次都变，缓存诊断永远在报新会话。
//
// reasoning item 被跳过：它带着每轮都变的 encrypted_content，而且不可读，
// 放进指纹只会让会话漂移。
func ResponsesView(body map[string]any) []any {
	out := []any{}
	if ins := asString(body["instructions"]); strings.TrimSpace(ins) != "" {
		out = append(out, map[string]any{"role": "system", "content": ins})
	}
	switch inp := body["input"].(type) {
	case string:
		out = append(out, map[string]any{"role": "user", "content": inp})
		return out
	case []any:
		for _, iraw := range inp {
			switch it := iraw.(type) {
			case string:
				out = append(out, map[string]any{"role": "user", "content": it})
				continue
			}
			item, ok := iraw.(map[string]any)
			if !ok {
				continue
			}
			typ := asString(item["type"])
			if typ == "" {
				typ = "message"
			}
			switch {
			case typ == "message":
				role := asString(item["role"])
				if role == "" {
					role = "user"
				}
				out = append(out, map[string]any{"role": role, "content": item["content"]})
			case typ == "function_call":
				id := asString(item["call_id"])
				if id == "" {
					id = asString(item["id"])
				}
				out = append(out, map[string]any{
					"role": "assistant", "content": nil,
					"tool_calls": []any{map[string]any{
						"id": id, "type": "function",
						"function": map[string]any{
							"name":      asString(item["name"]),
							"arguments": asString(item["arguments"]),
						}}},
				})
			case typ == "function_call_output":
				out = append(out, map[string]any{
					"role": "tool", "tool_call_id": asString(item["call_id"]),
					"content": item["output"]})
			case typ == "reasoning":
				continue
			case strings.HasSuffix(typ, "_call"):
				id := asString(item["call_id"])
				if id == "" {
					id = asString(item["id"])
				}
				out = append(out, map[string]any{
					"role": "assistant", "content": nil,
					"tool_calls": []any{map[string]any{
						"id": id, "type": "function",
						"function": map[string]any{
							"name":      typ,
							"arguments": jsonCompact(orEmpty(item["action"])),
						}}},
				})
			case strings.HasSuffix(typ, "_output"):
				out = append(out, map[string]any{
					"role": "tool", "tool_call_id": asString(item["call_id"]),
					"content": item["output"]})
			default:
				// 未知 item 不丢：用稳定序列化参与指纹，至少不会让它每次都
				// 算成“新增内容”。
				out = append(out, map[string]any{"role": "user", "content": jsonCompact(item)})
			}
		}
	}
	return out
}

func orEmpty(v any) any {
	if v == nil {
		return map[string]any{}
	}
	return v
}

// anthropicParts 把 Anthropic 的 content（str 或 block 列表）归一成 chat
// 风格的 parts。
//
// 为什么要转而不是原样塞：ScanModalities / MsgSignature 认的是 image_url
// 那一套，而 Anthropic 的图片是 {"type":"image","source":...}。原样塞进去，
// 图片块在指纹里会被算成空 URL —— 两张不同的截图会被判成同一条消息，会话和
// 缓存诊断都会串。
func anthropicParts(content any) []any {
	switch c := content.(type) {
	case string:
		return []any{map[string]any{"type": "text", "text": c}}
	case []any:
		out := []any{}
		for _, braw := range c {
			b, ok := braw.(map[string]any)
			if !ok {
				continue
			}
			typ := asString(b["type"])
			switch typ {
			case "text":
				out = append(out, map[string]any{"type": "text", "text": asString(b["text"])})
			case "image":
				src := asMap(b["source"])
				url := asString(src["url"])
				if url == "" && src["data"] != nil {
					mt := asString(src["media_type"])
					if mt == "" {
						mt = "image/png"
					}
					url = "data:" + mt + ";base64," + asString(src["data"])
				}
				out = append(out, map[string]any{"type": "image_url",
					"image_url": map[string]any{"url": url}})
			case "thinking", "redacted_thinking":
				// 与 responses 的 reasoning item 同理：每轮都变且不可读
				continue
			default:
				out = append(out, map[string]any{"type": "text", "text": jsonCompact(b)})
			}
		}
		return out
	}
	return []any{}
}

// MessagesView 把 Anthropic Messages 请求投影成 chat 形状的消息列表。
//
// 和 ResponsesView 一个用途。tool_use / tool_result 必须分别映射成
// assistant.tool_calls 与 tool 消息，否则一轮工具回环在指纹里会看不出
// “上一轮调了什么”。
func MessagesView(body map[string]any) []any {
	out := []any{}
	var sysText string
	switch s := body["system"].(type) {
	case string:
		sysText = s
	default:
		var b strings.Builder
		for _, part := range asList(s) {
			if p, ok := part.(map[string]any); ok {
				b.WriteString(asString(p["text"]))
			}
		}
		sysText = b.String()
	}
	if strings.TrimSpace(sysText) != "" {
		out = append(out, map[string]any{"role": "system", "content": sysText})
	}

	for _, mraw := range asList(body["messages"]) {
		m, ok := mraw.(map[string]any)
		if !ok {
			continue
		}
		role := asString(m["role"])
		if role == "" {
			role = "user"
		}
		if c, ok := m["content"].(string); ok {
			out = append(out, map[string]any{"role": role, "content": c})
			continue
		}
		blocks := asList(m["content"])
		if blocks == nil {
			continue
		}
		var parts []any
		var toolCalls []any
		var toolResults []map[string]any
		for _, braw := range blocks {
			b, ok := braw.(map[string]any)
			if !ok {
				continue
			}
			switch asString(b["type"]) {
			case "tool_use":
				input := b["input"]
				if input == nil {
					input = map[string]any{}
				}
				toolCalls = append(toolCalls, map[string]any{
					"id": asString(b["id"]), "type": "function",
					"function": map[string]any{
						"name":      asString(b["name"]),
						"arguments": jsonCompact(input),
					}})
			case "tool_result":
				toolResults = append(toolResults, b)
			default:
				parts = append(parts, anthropicParts([]any{b})...)
			}
		}
		// 一条 user 消息里可以同时有多个 tool_result：展开成多条 tool 消息，
		// 与 chat 协议的形状一致（一条 tool_calls 一个结果）。
		for _, b := range toolResults {
			out = append(out, map[string]any{
				"role": "tool", "tool_call_id": asString(b["tool_use_id"]),
				"content": anthropicParts(orEmpty(b["content"]))})
		}
		switch {
		case len(toolCalls) > 0:
			var content any
			if len(parts) > 0 {
				content = parts
			}
			out = append(out, map[string]any{"role": "assistant",
				"content": content, "tool_calls": toolCalls})
		case len(parts) > 0:
			out = append(out, map[string]any{"role": role, "content": parts})
		case len(toolResults) > 0:
			continue
		default:
			out = append(out, map[string]any{"role": role, "content": []any{}})
		}
	}
	return out
}

// compactMarkers 是客户端原地压缩的指纹。
//
// WorkBuddy 在长会话里做 in-place 压缩时，会在 system prompt 之后插一条
// <system-reminder data-role="compact-summary">，把前面几十万 token 的历史换成
// 一段摘要 —— 但 X-Conversation-ID 不变。于是同一个缓存命名空间里的前缀被
// 原地改写，上游只剩压缩点之前的部分（通常是那一大块 system prompt）还能命中。
// 实测两次都是 cached=33536。
var compactMarkers = []string{"compact-summary", `data-role="compact`, "compact_summary"}

// IsCompactMsg 判断这条消息是不是客户端插入的压缩摘要。
//
// 只扫开头一段：标记就在 system-reminder 的起始标签里，没必要为一条 23 万
// token 的请求去遍历全部文本。
func IsCompactMsg(m map[string]any) bool {
	if m == nil {
		return false
	}
	var head string
	switch c := m["content"].(type) {
	case string:
		head = truncate(c, 2000)
	case []any:
		var b strings.Builder
		for _, praw := range c {
			if p, ok := praw.(map[string]any); ok {
				b.WriteString(truncate(asString(p["text"]), 400))
			}
			if b.Len() > 2000 {
				break
			}
		}
		head = b.String()
	default:
		return false
	}
	for _, k := range compactMarkers {
		if strings.Contains(head, k) {
			return true
		}
	}
	return false
}
