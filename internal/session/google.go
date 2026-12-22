package session

import "strings"

// googleRole 把 Gemini 的 role 映射成 chat 形状的 role。
func googleRole(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "", "user":
		return "user"
	case "model", "assistant":
		return "assistant"
	case "system":
		return "system"
	case "function", "tool":
		return "tool"
	}
	return role
}

// googleMediaPart 把 Gemini 的 inlineData / fileData 归一成 chat 风格媒体块。
//
// 图片必须转成 image_url（data: URL），否则两张不同截图在指纹里会被算成
// 同一条消息 —— 和 Anthropic 投影里处理 image block 的理由完全相同。
// 非图片媒体用带摘要的稳定占位，避免把整段 base64 放进指纹。
func googleMediaPart(p map[string]any) any {
	inline := asMap(p["inlineData"])
	if inline == nil {
		inline = asMap(p["inline_data"])
	}
	if inline != nil {
		mime := asString(inline["mimeType"])
		if mime == "" {
			mime = asString(inline["mime_type"])
		}
		data := asString(inline["data"])
		switch {
		case strings.HasPrefix(mime, "image/"):
			return map[string]any{"type": "image_url",
				"image_url": map[string]any{"url": "data:" + mime + ";base64," + data}}
		case strings.HasPrefix(mime, "audio/"):
			return map[string]any{"type": "audio", "mimeType": mime, "data": data}
		case strings.HasPrefix(mime, "video/"):
			return map[string]any{"type": "video", "mimeType": mime, "data": data}
		default:
			return map[string]any{"type": "text",
				"text": "[file " + mime + " " + SHA(data, 24) + "]"}
		}
	}
	file := asMap(p["fileData"])
	if file == nil {
		file = asMap(p["file_data"])
	}
	if file != nil {
		mime := asString(file["mimeType"])
		if mime == "" {
			mime = asString(file["mime_type"])
		}
		uri := asString(file["fileUri"])
		if uri == "" {
			uri = asString(file["file_uri"])
		}
		if strings.HasPrefix(mime, "image/") {
			return map[string]any{"type": "image_url",
				"image_url": map[string]any{"url": uri}}
		}
		return map[string]any{"type": "text", "text": "[file " + mime + " " + uri + "]"}
	}
	return nil
}

// googleParts 投影 Gemini 的 parts[]：返回可见内容块、工具调用与工具结果。
//
// thought / thoughtSignature 一律跳过：它们带每轮都变的密文且不可读，进
// 指纹会让会话每轮漂移（与 responses 的 reasoning item 同理）。
func googleParts(parts []any) (content []any, toolCalls []any, toolResults []map[string]any) {
	for _, raw := range parts {
		p, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if thought, _ := p["thought"].(bool); thought {
			continue
		}
		sig := p["thoughtSignature"]
		if sig == nil {
			sig = p["thought_signature"]
		}
		if sig != nil && p["text"] == nil && p["functionCall"] == nil &&
			p["function_call"] == nil && p["functionResponse"] == nil &&
			p["function_response"] == nil && p["inlineData"] == nil &&
			p["inline_data"] == nil && p["fileData"] == nil && p["file_data"] == nil {
			continue
		}
		fc := asMap(p["functionCall"])
		if fc == nil {
			fc = asMap(p["function_call"])
		}
		if fc != nil {
			id := asString(p["id"])
			if id == "" {
				id = asString(fc["id"])
			}
			name := asString(fc["name"])
			if id == "" {
				id = name
			}
			args := fc["args"]
			if args == nil {
				args = map[string]any{}
			}
			toolCalls = append(toolCalls, map[string]any{
				"id": id, "type": "function",
				"function": map[string]any{
					"name":      name,
					"arguments": jsonCompact(args),
				},
			})
			continue
		}
		fr := asMap(p["functionResponse"])
		if fr == nil {
			fr = asMap(p["function_response"])
		}
		if fr != nil {
			id := asString(p["id"])
			if id == "" {
				id = asString(fr["id"])
			}
			name := asString(fr["name"])
			if id == "" {
				id = name
			}
			resp := fr["response"]
			if resp == nil {
				resp = map[string]any{}
			}
			toolResults = append(toolResults, map[string]any{
				"role": "tool", "tool_call_id": id, "content": jsonCompact(resp),
			})
			continue
		}
		if text, ok := p["text"].(string); ok && text != "" {
			content = append(content, map[string]any{"type": "text", "text": text})
			continue
		}
		if part := googleMediaPart(p); part != nil {
			content = append(content, part)
			continue
		}
		for _, key := range []string{"executableCode", "executable_code",
			"codeExecutionResult", "code_execution_result"} {
			if v := p[key]; v != nil {
				content = append(content, map[string]any{"type": "text", "text": jsonCompact(v)})
				break
			}
		}
	}
	return
}

// googleContentProjection 把 systemInstruction（Content 或 parts 列表）投影成内容块。
func googleContentProjection(c any) []any {
	switch x := c.(type) {
	case string:
		if strings.TrimSpace(x) == "" {
			return nil
		}
		return []any{map[string]any{"type": "text", "text": x}}
	case []any:
		content, _, _ := googleParts(x)
		return content
	case map[string]any:
		if parts := asList(x["parts"]); parts != nil {
			content, _, _ := googleParts(parts)
			return content
		}
		if s := asString(x["text"]); s != "" {
			return []any{map[string]any{"type": "text", "text": s}}
		}
	}
	return nil
}

// GoogleView 把 Gemini generateContent 请求投影成 chat 形状的消息列表。
//
// 只为复用会话识别、缓存诊断与模态统计：systemInstruction 变 system 消息，
// contents[].parts[] 里的 text / inlineData / functionCall / functionResponse
// 分别映射成文本、图片、tool_calls 与 tool 消息。
func GoogleView(body map[string]any) []any {
	out := []any{}
	sys := body["systemInstruction"]
	if sys == nil {
		sys = body["system_instruction"]
	}
	if sc := googleContentProjection(sys); len(sc) > 0 {
		out = append(out, map[string]any{"role": "system", "content": sc})
	}
	if cc := asString(body["cachedContent"]); strings.TrimSpace(cc) != "" {
		out = append(out, map[string]any{"role": "system", "content": "[cachedContent] " + cc})
	}
	for _, craw := range asList(body["contents"]) {
		c, ok := craw.(map[string]any)
		if !ok {
			continue
		}
		role := googleRole(asString(c["role"]))
		content, toolCalls, toolResults := googleParts(asList(c["parts"]))
		for _, tr := range toolResults {
			out = append(out, tr)
		}
		switch {
		case len(toolCalls) > 0:
			var cv any
			if len(content) > 0 {
				cv = content
			}
			out = append(out, map[string]any{"role": "assistant",
				"content": cv, "tool_calls": toolCalls})
		case len(content) > 0:
			out = append(out, map[string]any{"role": role, "content": content})
		case len(toolResults) > 0:
			// 已经展开成 tool 消息
		default:
			out = append(out, map[string]any{"role": role, "content": []any{}})
		}
	}
	return out
}

// interactionsPart 把 Interactions API 的 content item 归一成 chat 风格内容块。
func interactionsPart(it map[string]any) map[string]any {
	typ := asString(it["type"])
	switch {
	case typ == "text" || typ == "":
		if s := asString(it["text"]); s != "" {
			return map[string]any{"type": "text", "text": s}
		}
	case strings.Contains(typ, "image"):
		url := asString(it["url"])
		mime := asString(it["mime_type"])
		if mime == "" {
			mime = asString(it["mimeType"])
		}
		if data := asString(it["data"]); data != "" {
			if mime == "" {
				mime = "image/png"
			}
			url = "data:" + mime + ";base64," + data
		}
		if src := asMap(it["source"]); src != nil {
			if url == "" {
				url = asString(src["url"])
			}
			if url == "" && src["data"] != nil {
				mt := asString(src["media_type"])
				if mt == "" {
					mt = mime
				}
				if mt == "" {
					mt = "image/png"
				}
				url = "data:" + mt + ";base64," + asString(src["data"])
			}
		}
		if url == "" {
			url = SHA(jsonCompact(it), 24)
		}
		return map[string]any{"type": "image_url",
			"image_url": map[string]any{"url": url}}
	}
	// 未知块用稳定序列化，超长内容摘要化，避免把整段 base64 塞进指纹。
	s := jsonCompact(it)
	if len(s) > 4096 {
		s = "sha:" + SHA(s, 24)
	}
	if s == "" {
		return nil
	}
	return map[string]any{"type": "text", "text": s}
}

// InteractionsView 把 Gemini Interactions API 请求投影成 chat 形状。
//
// input 可以是字符串，也可以是 content item 列表；system_instruction 与
// generateContent 的 systemInstruction 同义。previous_interaction_id 表示
// 服务端状态化续轮（客户端不重发历史），这里只把它记成一条稳定占位，让
// 同一链路至少能被识别成相关请求。
func InteractionsView(body map[string]any) []any {
	out := []any{}
	sys := body["system_instruction"]
	if sys == nil {
		sys = body["systemInstruction"]
	}
	if s, ok := sys.(string); ok {
		if strings.TrimSpace(s) != "" {
			out = append(out, map[string]any{"role": "system", "content": s})
		}
	} else if sc := googleContentProjection(sys); len(sc) > 0 {
		out = append(out, map[string]any{"role": "system", "content": sc})
	}
	prev := asString(body["previous_interaction_id"])
	if prev == "" {
		prev = asString(body["previousInteractionId"])
	}
	if strings.TrimSpace(prev) != "" {
		out = append(out, map[string]any{"role": "assistant",
			"content": "[previous_interaction] " + prev})
	}
	switch inp := body["input"].(type) {
	case string:
		if inp != "" {
			out = append(out, map[string]any{"role": "user", "content": inp})
		}
	case []any:
		var parts []any
		flush := func() {
			if len(parts) > 0 {
				out = append(out, map[string]any{"role": "user", "content": parts})
				parts = nil
			}
		}
		for _, raw := range inp {
			switch it := raw.(type) {
			case string:
				if it != "" {
					parts = append(parts, map[string]any{"type": "text", "text": it})
				}
			case map[string]any:
				if role := asString(it["role"]); role != "" {
					flush()
					switch c := it["content"].(type) {
					case string:
						out = append(out, map[string]any{"role": googleRole(role), "content": c})
					case []any:
						content, _, _ := googleParts(c)
						if len(content) > 0 {
							out = append(out, map[string]any{"role": googleRole(role), "content": content})
						}
					default:
						out = append(out, map[string]any{"role": googleRole(role), "content": jsonCompact(it)})
					}
					continue
				}
				if part := interactionsPart(it); part != nil {
					parts = append(parts, part)
				}
			}
		}
		flush()
	case nil:
	default:
		out = append(out, map[string]any{"role": "user", "content": jsonCompact(inp)})
	}
	return out
}
