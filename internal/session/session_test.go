package session

import (
	"net/http"
	"strings"
	"sync"
	"testing"
)

// memSpool 是内存版的持久化，用来验证"重启后还能认出同一个会话"。
type memSpool struct {
	mu   sync.Mutex
	sp   map[string]PrefixRow // digest -> row
	cp   map[string]PrefixRow // sid -> row
	save int
}

func newMemSpool() *memSpool {
	return &memSpool{sp: map[string]PrefixRow{}, cp: map[string]PrefixRow{}}
}

func (m *memSpool) LoadSessionPrefix() ([]PrefixRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []PrefixRow
	for _, r := range m.sp {
		out = append(out, r)
	}
	return out, nil
}

func (m *memSpool) SaveSessionPrefix(sid string, n int, digest string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sp[digest] = PrefixRow{SID: sid, N: n, Digest: digest}
	m.save++
}

func (m *memSpool) LoadConvPrefix() ([]PrefixRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []PrefixRow
	for _, r := range m.cp {
		out = append(out, r)
	}
	return out, nil
}

func (m *memSpool) SaveConvPrefix(sid string, n int, digest string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cp[sid] = PrefixRow{SID: sid, N: n, Digest: digest}
}

func msg(role, content string) map[string]any {
	return map[string]any{"role": role, "content": content}
}

func headers(kv ...string) http.Header {
	h := http.Header{}
	for i := 0; i+1 < len(kv); i += 2 {
		h.Set(kv[i], kv[i+1])
	}
	return h
}

func TestNormalizeStripsVolatileText(t *testing.T) {
	strip := "当前时间: 2026-12-15T19:40:11+08:00，请回答"
	a := Normalize(strip, true)
	b := Normalize("当前时间: 2027-01-01T08:00:00+08:00，请回答", true)
	if a != b {
		t.Fatalf("时间戳应被归一化成同一个值:\n %q\n %q", a, b)
	}
	if !strings.Contains(a, "\x00") {
		t.Fatal("归一化应留下占位符")
	}
	// 关掉归一化时保持原样（缓存诊断必须看原始字节）
	if Normalize(strip, false) != strip {
		t.Fatal("strip=false 时不该改动文本")
	}
	// current_time 整块也要归一化
	if Normalize("<current_time>x</current_time>", true) != "\x00" {
		t.Fatalf("current_time 块应整体替换: %q", Normalize("<current_time>x</current_time>", true))
	}
}

func TestMsgSignatureDistinguishesToolCalls(t *testing.T) {
	a := map[string]any{"role": "assistant", "content": nil,
		"tool_calls": []any{map[string]any{"id": "call_1", "type": "function",
			"function": map[string]any{"name": "read", "arguments": `{"p":"a"}`}}}}
	b := map[string]any{"role": "assistant", "content": nil,
		"tool_calls": []any{map[string]any{"id": "call_2", "type": "function",
			"function": map[string]any{"name": "read", "arguments": `{"p":"b"}`}}}}
	if MsgSignature(a, true) == MsgSignature(b, true) {
		t.Fatal("不同的 tool_calls 必须得到不同指纹，否则会话 id 会串号")
	}
	// 同一内容重复计算必须稳定（map 键顺序不能影响结果）
	if MsgSignature(a, true) != MsgSignature(a, true) {
		t.Fatal("指纹不稳定")
	}
}

func TestMsgSignatureNormalizesImages(t *testing.T) {
	img := func(url string) map[string]any {
		return map[string]any{"role": "user", "content": []any{map[string]any{
			"type": "image_url", "image_url": map[string]any{"url": url}}}}
	}
	if MsgSignature(img("https://x/a.png"), true) == MsgSignature(img("https://x/b.png"), true) {
		t.Fatal("两张不同的图片必须得到不同指纹")
	}
	big1 := "data:image/png;base64," + strings.Repeat("A", 100000)
	if MsgSignature(img(big1), true) != MsgSignature(img(big1), true) {
		t.Fatal("大对象摘要必须稳定")
	}
}

func TestPrefixRegistryReusesSessionOnAppend(t *testing.T) {
	r := NewRegistry(ModePrefix, 64, true, nil)
	turn1 := []any{msg("system", "sys"), msg("user", "a")}
	sid1, match1 := r.Resolve(r.BuildSig(turn1), "m", "")
	if match1 != 0 {
		t.Fatalf("首轮不该有前缀匹配: %d", match1)
	}
	turn2 := append(turn1, msg("assistant", "b"))
	sid2, match2 := r.Resolve(r.BuildSig(turn2), "m", "")
	if sid2 != sid1 {
		t.Fatalf("追加一轮应复用同一会话: %s -> %s", sid1, sid2)
	}
	if match2 != 2 {
		t.Fatalf("前缀匹配条数 = %d, want 2", match2)
	}
	// 中间某条被改写：前缀模式**会**换键 —— 这正是它的已知弱点（实测 27 次
	// 冷启动里 77% 属于"内容改写导致键漂移"），也是 conv 模式成为默认的原因。
	// 这里把行为固定下来，防止有人"顺手修好"它却破坏了与老行为的对照。
	turn3 := []any{msg("system", "sys"), msg("user", "a-changed"), msg("assistant", "b")}
	sid3, match3 := r.Resolve(r.BuildSig(turn3), "m", "")
	if sid3 == sid1 {
		t.Fatal("prefix 模式的键由内容决定，中段改写应当换键（这是 conv 模式存在的理由）")
	}
	if match3 != 0 {
		t.Fatalf("整体不一致时前缀匹配应为 0, 得到 %d", match3)
	}
}

func TestConvModeIgnoresContentChanges(t *testing.T) {
	r := NewRegistry(ModeConv, 64, true, nil)
	h := headers("X-Conversation-ID", "conv-abc")
	turn1 := []any{msg("system", "sys"), msg("user", "a")}
	sid1, _ := r.Resolve(r.BuildSig(turn1), "m", Affinity(h))
	// 内容整体重写（比如客户端改写了 system prompt），但会话头没变
	turn2 := []any{msg("system", "sys rewritten"), msg("user", "a"), msg("assistant", "b")}
	sid2, _ := r.Resolve(r.BuildSig(turn2), "m", Affinity(h))
	if sid1 != sid2 {
		t.Fatalf("conv 模式的键必须只由 header 决定: %s -> %s", sid1, sid2)
	}
	// 换一个会话头就是另一个命名空间
	sid3, _ := r.Resolve(r.BuildSig(turn1), "m", Affinity(headers("X-Conversation-ID", "conv-xyz")))
	if sid3 == sid1 {
		t.Fatal("不同的 X-Conversation-ID 必须是不同的会话")
	}
}

func TestConvModeRecoversMatchLenAfterRestart(t *testing.T) {
	spool := newMemSpool()
	h := headers("X-Conversation-ID", "conv-restart")
	r1 := NewRegistry(ModeConv, 64, true, spool)
	turn1 := []any{msg("system", "sys"), msg("user", "a"), msg("assistant", "b")}
	sid1, _ := r1.Resolve(r1.BuildSig(turn1), "m", Affinity(h))

	// 重启：内存表全丢，只剩库里的摘要
	r2 := NewRegistry(ModeConv, 64, true, spool)
	turn2 := append(turn1, msg("user", "c"))
	sid2, match := r2.Resolve(r2.BuildSig(turn2), "m", Affinity(h))
	if sid2 != sid1 {
		t.Fatalf("conv 模式的 sid 是 header 的纯函数，重启不该变: %s -> %s", sid1, sid2)
	}
	if match != 3 {
		t.Fatalf("重启后应能靠库里摘要算出前缀匹配 3 条, 得到 %d", match)
	}
}

func TestPrefixModeRecoversIdentityAfterRestart(t *testing.T) {
	spool := newMemSpool()
	r1 := NewRegistry(ModePrefix, 64, true, spool)
	turn1 := []any{msg("system", "sys"), msg("user", "a"), msg("assistant", "b")}
	sid1, _ := r1.Resolve(r1.BuildSig(turn1), "m", "")

	r2 := NewRegistry(ModePrefix, 64, true, spool)
	turn2 := append(turn1, msg("user", "c"))
	sid2, match := r2.Resolve(r2.BuildSig(turn2), "m", "")
	if sid2 != sid1 {
		t.Fatalf("重启后应靠前缀摘要认回同一会话: %s -> %s", sid1, sid2)
	}
	if match != 3 {
		t.Fatalf("重启后前缀匹配 = %d, want 3", match)
	}
}

func TestFirstUserAndOffModes(t *testing.T) {
	r := NewRegistry(ModeFirstUser, 16, true, nil)
	a := []any{msg("system", "s"), msg("user", "u"), msg("assistant", "a"), msg("user", "x")}
	b := []any{msg("system", "s"), msg("user", "u"), msg("assistant", "a"), msg("user", "y")}
	sidA, matchA := r.Resolve(r.BuildSig(a), "m", "")
	sidB, _ := r.Resolve(r.BuildSig(b), "m", "")
	if sidA != sidB {
		t.Fatal("first-user 模式只看前三条，后文不同也该同一个会话")
	}
	if matchA != 3 {
		t.Fatalf("first-user 的 matchLen 应为 3, 得到 %d", matchA)
	}

	off := NewRegistry(ModeOff, 16, true, nil)
	s1, _ := off.Resolve(r.BuildSig(a), "m", "")
	s2, _ := off.Resolve(r.BuildSig(a), "m", "")
	if s1 == s2 {
		t.Fatal("off 模式每次都应产生新键")
	}
}

func TestResponsesViewProjectsToolLoop(t *testing.T) {
	body := map[string]any{
		"instructions": "sys",
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "hi"},
			map[string]any{"type": "reasoning", "encrypted_content": "每轮都变"},
			map[string]any{"type": "function_call", "call_id": "c1",
				"name": "read", "arguments": `{"p":"a"}`},
			map[string]any{"type": "function_call_output", "call_id": "c1",
				"output": "file content"},
		},
	}
	view := ResponsesView(body)
	if len(view) != 4 {
		t.Fatalf("应投影出 4 条 (system/user/assistant-tool/tool), 得到 %d: %+v", len(view), view)
	}
	if view[0].(map[string]any)["role"] != "system" {
		t.Fatal("instructions 应变成 system 消息")
	}
	asst := view[2].(map[string]any)
	if asst["role"] != "assistant" || asst["tool_calls"] == nil {
		t.Fatalf("function_call 应映射成 assistant.tool_calls: %+v", asst)
	}
	tool := view[3].(map[string]any)
	if tool["role"] != "tool" || tool["tool_call_id"] != "c1" {
		t.Fatalf("function_call_output 应映射成 tool 消息: %+v", tool)
	}
	// reasoning 带 encrypted_content，每轮都变，绝不能进指纹
	for _, m := range view {
		if strings.Contains(toString(m), "encrypted") {
			t.Fatal("reasoning item 不该进投影")
		}
	}
	// 投影必须确定性：同一 body 两次得到同样指纹
	r := NewRegistry(ModePrefix, 16, true, nil)
	if r.BuildSig(ResponsesView(body))[0] != r.BuildSig(ResponsesView(body))[0] {
		t.Fatal("投影不确定")
	}
}

func TestMessagesViewProjectsToolLoop(t *testing.T) {
	body := map[string]any{
		"system": []any{map[string]any{"type": "text", "text": "sys prompt"}},
		"messages": []any{
			map[string]any{"role": "user", "content": "查一下天气"},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "thinking", "thinking": "每轮都变"},
				map[string]any{"type": "tool_use", "id": "tu1", "name": "weather",
					"input": map[string]any{"city": "SH"}},
			}},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "tu1",
					"content": []any{map[string]any{"type": "text", "text": "晴"}}},
			}},
		},
	}
	view := MessagesView(body)
	if len(view) != 4 {
		t.Fatalf("应投影出 4 条, 得到 %d: %+v", len(view), view)
	}
	if view[0].(map[string]any)["content"] != "sys prompt" {
		t.Fatalf("system 块应拼成一条 system 消息: %+v", view[0])
	}
	if view[2].(map[string]any)["tool_calls"] == nil {
		t.Fatal("tool_use 应映射成 tool_calls")
	}
	tool := view[3].(map[string]any)
	if tool["role"] != "tool" || tool["tool_call_id"] != "tu1" {
		t.Fatalf("tool_result 应映射成 tool 消息: %+v", tool)
	}
	for _, m := range view {
		if strings.Contains(toString(m), "每轮都变") {
			t.Fatal("thinking 块不该进投影")
		}
	}
}

func toString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case map[string]any:
		out := ""
		for k, vv := range x {
			out += k + "=" + toString(vv) + ";"
		}
		return out
	case []any:
		out := ""
		for _, vv := range x {
			out += toString(vv) + ";"
		}
		return out
	}
	return ""
}

func TestScanModalities(t *testing.T) {
	msgs := []any{
		msg("user", "纯文本"),
		map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "看图"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AAA"}},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://x/b.png"}},
		}},
	}
	m := ScanModalities(msgs)
	if m.Count != 2 {
		t.Fatalf("图片数 = %d, want 2", m.Count)
	}
	if !strings.Contains(m.Labels, "image") || !strings.Contains(m.Labels, "text") {
		t.Fatalf("模态标签 = %q", m.Labels)
	}
}

func TestIsCompactMsg(t *testing.T) {
	if !IsCompactMsg(map[string]any{"role": "system",
		"content": `<system-reminder data-role="compact-summary">摘要</system-reminder>`}) {
		t.Fatal("压缩摘要应被识别出来")
	}
	if IsCompactMsg(map[string]any{"role": "user", "content": "普通消息"}) {
		t.Fatal("普通消息不该被误判成压缩")
	}
	if IsCompactMsg(map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "text", "text": "compact_summary 在这里"}}}) == false {
		t.Fatal("list 形态的内容也要能识别")
	}
}

// TestSigCacheDigestsLongStrings：65KB~256KB 的字符串 content 以前原样进
// 缓存键，20,000 条最坏能撑到几个 GB；必须和列表内容一样先哈希成摘要。
func TestSigCacheDigestsLongStrings(t *testing.T) {
	r := NewRegistry(ModePrefix, 64, true, nil)
	big := strings.Repeat("长", 40000) // 约 120KB UTF-8：>64KB 且 <256KB
	sig := r.BuildSig([]any{map[string]any{"role": "user", "content": big}})
	if len(sig) != 1 || sig[0] == "" {
		t.Fatalf("签名异常: %v", sig)
	}
	r.sigMu.RLock()
	defer r.sigMu.RUnlock()
	if len(r.sigCache) != 1 {
		t.Fatalf("应有 1 条缓存键, 得到 %d", len(r.sigCache))
	}
	for k := range r.sigCache {
		if len(k) > 1024 {
			t.Fatalf("长字符串被原样放进缓存键（长度 %d）", len(k))
		}
		if !strings.Contains(k, "sha:") {
			t.Fatalf("长字符串内容应被摘要: %.80s", k)
		}
	}
}

func TestAgentTypeAndLineage(t *testing.T) {
	h := headers("X-Agent-Type", "  SUB-AGENT  ", "X-Conversation-ID", "abcdefghijk")
	if got := AgentType(h); got != "sub-agent" {
		t.Fatalf("AgentType = %q（应小写并保留 [a-z0-9._-]）", got)
	}
	// 中文/全角不该被当成字母放进去
	if got := AgentType(headers("X-Agent-Type", "中文类型")); got != "" {
		t.Fatalf("非 ASCII 字符应被过滤干净: %q", got)
	}
	hint := LineageHint(h)
	// 血缘摘要保留原始大小写（它只是把客户端声明的东西抄进日志，不做归一化）
	if !strings.Contains(hint, "agent=SUB-AGENT") || !strings.Contains(hint, "conv=abcdefgh") {
		t.Fatalf("血缘摘要 = %q", hint)
	}
	if LineageHint(nil) != "" {
		t.Fatal("没有头时应返回空串（不占日志）")
	}
	if Affinity(headers("x-session-id", "  sess-affinity-1  ")) != "sess-affinity-1" {
		t.Fatal("没有 X-Conversation-ID 时应回退到客户端会话头（x-session-id）")
	}
	if Affinity(headers("x-opencode-session", "ses_abc")) != "ses_abc" {
		t.Fatal("原生 opencode 的 x-opencode-session 也应作为会话亲和来源")
	}
	if Affinity(headers("x-session-id", "null")) != "" {
		t.Fatal("null/undefined 之类的占位值不能当会话 id")
	}
	// X-Conversation-ID 仍然优先于其它会话头
	if got := Affinity(headers("X-Conversation-ID", "conv-1", "x-session-id", "sess-1")); got != "conv-1" {
		t.Fatalf("X-Conversation-ID 应优先: %q", got)
	}
	if Affinity(headers("X-Conversation-ID", "  c1  ")) != "c1" {
		t.Fatal("Affinity 应 trim")
	}
}

func TestFirstUserModeCountsNewAndReused(t *testing.T) {
	r := NewRegistry(ModeFirstUser, 64, true, nil)
	msgs := []any{
		map[string]any{"role": "system", "content": "sys"},
		map[string]any{"role": "user", "content": "hi"},
	}
	sig := r.BuildSig(msgs)
	sid1, _ := r.Resolve(sig, "m", "")
	sid2, _ := r.Resolve(sig, "m", "")
	if sid1 != sid2 {
		t.Fatalf("同一前缀应得到同一会话: %q != %q", sid1, sid2)
	}
	st := r.Stats()
	if st["new_sessions"] != 1 || st["reused"] != 1 {
		t.Fatalf("first-user 统计不对: %+v", st)
	}
	other := r.BuildSig([]any{
		map[string]any{"role": "system", "content": "sys2"},
		map[string]any{"role": "user", "content": "yo"},
	})
	_, _ = r.Resolve(other, "m", "")
	st = r.Stats()
	if st["new_sessions"] != 2 || st["reused"] != 1 {
		t.Fatalf("新会话应计入 new_sessions: %+v", st)
	}
}

func TestValidAffinity(t *testing.T) {
	if got := ValidAffinity("  abc-123  "); got != "abc-123" {
		t.Fatalf("合法会话 id 应 trim 后返回: %q", got)
	}
	for _, bad := range []string{"", "a\nb", "a\rb", "null", "UNDEFINED", "中文", strings.Repeat("x", 257)} {
		if got := ValidAffinity(bad); got != "" {
			t.Fatalf("非法值 %q 应返回空串, 得到 %q", bad, got)
		}
	}
}
