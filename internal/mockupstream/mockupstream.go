// Package mockupstream 是一个"假上游"，用来在不花额度的前提下跑开发与测试。
//
// 它实现四套协议的原生端点（chat / responses / messages / Google v1beta）、
// 流式与非流式、用量与缓存命中字段，以及几种故障注入（首字慢、吐字慢、
// 固定状态码、按 key 淘汰）。集成测试拿它当上游，`simple-llm-router mock`
// 拿它当手动调试目标。
package mockupstream

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// KeyFail 是"这个 key 一定会失败多少次"的注入。
type KeyFail struct {
	Status int
	Times  int
	Body   string
}

// Config 控制假上游的行为。
type Config struct {
	// CachedTokens 是回给下游的缓存命中 token 数，用来测缓存率与诊断。
	CachedTokens int
	// OutputTokens 是"生成"多少个 token（只影响 usage 数字）。
	OutputTokens int
	// PromptTokens 固定回这个输入长度；0 表示按请求体里消息数估一个。
	PromptTokens int
	// TTFTDelay 是"想清楚"的时间，用来测首字超时。
	TTFTDelay time.Duration
	// ChunkDelay 是流内每一块之间的间隔，用来测流内 idle 超时。
	ChunkDelay time.Duration
	// SplitFinish 为 true 时，chat 流式在内容块之后单独发一帧带
	// finish_reason 的结束块，再隔 SplitFinishDelay 发 data: [DONE]
	// （复刻 deepseek-v4.1-flash-eco 的真实分块方式）。
	SplitFinish      bool
	SplitFinishDelay time.Duration
	// BurstContent 为 true 时把全部内容帧拼成一次写入、只 Flush 一次，
	// 复刻上游把整段回复攒到最后一次性下发的情况：首字与末字同刻到达，
	// 代理测不出解码速度（gen=0），只能报端到端。
	BurstContent bool
	// Status 非 0 时所有生成端点都回这个状态码（4xx/5xx 注入）。
	Status int
	// StatusBody 是注入错误时的响应体。
	StatusBody string
	// AbortAfterFirstChunk 为 true 时，chat 流式在发出响应头与一个内容块后
	// 直接断开 TCP 连接（不写 chunked 终止块），模拟上游中途 RST / 断流。
	AbortAfterFirstChunk bool
	// FailKeys 按 bearer token 注入"key 淘汰"：前 Times 次回 Status。
	FailKeys map[string]*KeyFail
	// RequireKey 非空时校验 Authorization 必须等于它（测访问口令与 key 传递）。
	RequireKey string
	// SessionHeader 为 true 时要求带 x-opencode-session，缺失即 400。
	SessionHeader bool
	// Models 是 /v1/models 回的内容。
	Models []string
}

// Call 是收到的一次请求（给测试断言用）。
type Call struct {
	Path     string
	RawQuery string
	Model    string
	Stream   bool
	Auth     string
	Session  string
	// CommandCodeSession 是 CommandCode-Session-Id 请求头的值。
	CommandCodeSession string
	// AnthropicVersion / AnthropicBeta 用来断言协议头有没有被透传。
	AnthropicVersion string
	AnthropicBeta    string
	// Headers 是收到的全部请求头（名字已规范化），用来断言客户端身份。
	Headers map[string]string
	Body    map[string]any
	// RawBody 是上游收到的原始请求体字节（断言逐字节透传用）。
	RawBody []byte
}

// Server 是假上游的运行时。
type Server struct {
	cfg Config

	mu    sync.Mutex
	calls []Call
	usage map[string]int // key -> 已经失败过几次
}

// New 造一个假上游。
func New(cfg Config) *Server {
	if cfg.OutputTokens == 0 {
		cfg.OutputTokens = 7
	}
	if cfg.Models == nil {
		cfg.Models = []string{"deepseek-v4.1-flash", "subq-savant-1.4-free",
			"claude-haiku-5-5"}
	}
	return &Server{cfg: cfg, usage: map[string]int{}}
}

// Calls 返回收到过的请求副本。
func (s *Server) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Call, len(s.calls))
	copy(out, s.calls)
	return out
}

// SetStatus 运行期改注入的状态码（0 表示恢复正常）。测试用它模拟"上游挂了
// 又活了"，不用重启服务。
func (s *Server) SetStatus(status int) {
	s.mu.Lock()
	s.cfg.Status = status
	s.mu.Unlock()
}

func (s *Server) status() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.Status
}

// headerSnapshot 把请求头拷成普通 map（名字已规范化），供断言使用。
func headerSnapshot(r *http.Request) map[string]string {
	out := make(map[string]string, len(r.Header))
	for name := range r.Header {
		out[name] = r.Header.Get(name)
	}
	return out
}

// Reset 清空记录（测试的多个阶段之间用）。
func (s *Server) Reset() {
	s.mu.Lock()
	s.calls = nil
	s.usage = map[string]int{}
	s.mu.Unlock()
}

func (s *Server) Handler() http.Handler { return http.HandlerFunc(s.serve) }

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if path == "/v1/models" || strings.HasSuffix(path, "/models") {
		// 目录请求也记一笔：它同样会带客户端身份头，测试要能断言这一点。
		s.mu.Lock()
		s.calls = append(s.calls, Call{Path: path, Headers: headerSnapshot(r)})
		s.mu.Unlock()
		s.handleModels(w)
		return
	}
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	model, _ := body["model"].(string)
	stream, _ := body["stream"].(bool)
	googlePath := strings.Contains(path, "v1beta")
	if googlePath {
		if m := googleModelFromPath(path); m != "" {
			model = m
		}
		if strings.Contains(path, ":streamGenerateContent") {
			stream = true
		}
	}
	auth := r.Header.Get("Authorization")
	sid := r.Header.Get("x-opencode-session")
	ccSession := r.Header.Get("CommandCode-Session-Id")
	anthropicVersion := r.Header.Get("anthropic-version")
	anthropicBeta := r.Header.Get("anthropic-beta")

	headers := headerSnapshot(r)

	s.mu.Lock()
	s.calls = append(s.calls, Call{Path: path, RawQuery: r.URL.RawQuery,
		Model: model, Stream: stream,
		Auth: auth, Session: sid, CommandCodeSession: ccSession, AnthropicVersion: anthropicVersion,
		AnthropicBeta: anthropicBeta, Headers: headers, Body: body,
		RawBody: append([]byte(nil), raw...)})
	s.mu.Unlock()

	if s.cfg.RequireKey != "" && auth != "Bearer "+s.cfg.RequireKey {
		writeErr(w, 401, "invalid api key")
		return
	}
	if s.cfg.SessionHeader && sid == "" {
		writeErr(w, 400, "missing x-opencode-session")
		return
	}
	if st := s.status(); st != 0 {
		writeStatus(w, st, s.cfg.StatusBody)
		return
	}
	if fail := s.nextKeyFail(auth); fail != nil {
		writeStatus(w, fail.Status, fail.Body)
		return
	}
	if s.cfg.TTFTDelay > 0 {
		select {
		case <-time.After(s.cfg.TTFTDelay):
		case <-r.Context().Done():
			return
		}
	}

	prompt := s.cfg.PromptTokens
	if prompt == 0 {
		prompt = 1 + len(asList(body["messages"]))*3 + len(asList(body["input"])) +
			len(asList(body["contents"]))*3
	}
	switch {
	case strings.Contains(path, "count_tokens"):
		writeJSON(w, 200, map[string]any{"input_tokens": prompt})
	case googlePath && strings.Contains(path, ":countTokens"):
		writeJSON(w, 200, map[string]any{"totalTokens": prompt})
	case googlePath && strings.Contains(path, "/interactions"):
		s.googleInteractions(w, model, stream, prompt)
	case googlePath:
		s.googleGenerate(w, model, stream, prompt)
	case strings.Contains(path, "responses"):
		s.responses(w, model, stream, prompt)
	case strings.Contains(path, "messages"):
		s.messages(w, model, stream, prompt)
	default:
		s.chat(w, model, stream, prompt)
	}
}

func (s *Server) nextKeyFail(auth string) *KeyFail {
	s.mu.Lock()
	defer s.mu.Unlock()
	fail, ok := s.cfg.FailKeys[auth]
	if !ok {
		return nil
	}
	if fail.Times <= 0 {
		return nil
	}
	s.usage[auth]++
	fail.Times--
	body := fail.Body
	if body == "" {
		body = fmt.Sprintf(`{"error":{"type":"rate_limit_error","message":"mock quota exhausted for %s"}}`, auth)
	}
	return &KeyFail{Status: fail.Status, Times: fail.Times, Body: body}
}

func (s *Server) handleModels(w http.ResponseWriter) {
	data := make([]map[string]any, 0, len(s.cfg.Models))
	for _, id := range s.cfg.Models {
		data = append(data, map[string]any{
			"id": id, "name": id, "family": "mock",
			"limit":        map[string]any{"context": 1000000, "output": 384000},
			"capabilities": map[string]any{"tools": map[string]any{"supported": true}},
			"modalities":   map[string]any{"input": []any{"text", "image"}},
		})
	}
	writeJSON(w, 200, map[string]any{"object": "list", "data": data})
}

// cachedFor 是回给下游的缓存命中数，永远不超过 prompt —— 真实上游不可能
// 命中比输入还多，假上游要是返回 900/4，面板会算出 22500% 的命中率，
// 让人以为是代理算错了。
func (s *Server) cachedFor(prompt int) int {
	if s.cfg.CachedTokens > prompt {
		return prompt
	}
	return s.cfg.CachedTokens
}

func (s *Server) usageBlock(prompt int) map[string]any {
	oc := map[string]any{"list_cost": 0.0042, "allowance": 0.0021,
		"billing_source": "go"}
	return map[string]any{
		"prompt_tokens":     prompt,
		"completion_tokens": s.cfg.OutputTokens,
		"total_tokens":      prompt + s.cfg.OutputTokens,
		"prompt_tokens_details": map[string]any{
			"cached_tokens": s.cachedFor(prompt),
		},
		"opencode": oc,
	}
}

func (s *Server) chat(w http.ResponseWriter, model string, stream bool, prompt int) {
	id := "chatcmpl-mock"
	if !stream {
		writeJSON(w, 200, map[string]any{
			"id": id, "object": "chat.completion", "model": model,
			"choices": []any{map[string]any{
				"index": 0, "finish_reason": "stop",
				"message": map[string]any{"role": "assistant", "content": "hello from mock"},
			}},
			"usage": s.usageBlock(prompt),
		})
		return
	}
	if s.cfg.AbortAfterFirstChunk {
		abortAfterFirstChunk(w, id, model)
		return
	}
	flusher := startSSE(w)
	chunks := []string{"hello", " from", " mock"}
	if s.cfg.BurstContent {
		// 一次性写完：所有内容帧 + usage + [DONE] 都在同一个写里，
		// 上游侧不存在"逐字吐字"的时间窗口。
		var b strings.Builder
		for _, c := range chunks {
			b.WriteString(sseLine(map[string]any{
				"id": id, "object": "chat.completion.chunk", "model": model,
				"choices": []any{map[string]any{
					"index": 0, "delta": map[string]any{"content": c},
				}},
			}))
		}
		b.WriteString(sseLine(map[string]any{
			"id": id, "object": "chat.completion.chunk", "model": model,
			"choices": []any{map[string]any{
				"index": 0, "finish_reason": "stop", "delta": map[string]any{},
			}},
			"usage": s.usageBlock(prompt),
		}))
		b.WriteString("data: [DONE]\n\n")
		_, _ = io.WriteString(w, b.String())
		flusher.Flush()
		return
	}
	for _, c := range chunks {
		writeSSE(w, "", map[string]any{
			"id": id, "object": "chat.completion.chunk", "model": model,
			"choices": []any{map[string]any{
				"index": 0, "delta": map[string]any{"content": c},
			}},
		})
		flusher.Flush()
		if s.cfg.ChunkDelay > 0 {
			time.Sleep(s.cfg.ChunkDelay)
		}
	}
	if s.cfg.SplitFinish {
		// eco 的真实分块：finish_reason 与 usage 在同一帧，[DONE] 另起一块、晚一点到。
		writeSSE(w, "", map[string]any{
			"id": id, "object": "chat.completion.chunk", "model": model,
			"choices": []any{map[string]any{
				"index": 0, "finish_reason": "stop", "delta": map[string]any{},
			}},
			"usage": s.usageBlock(prompt),
		})
		flusher.Flush()
		if s.cfg.SplitFinishDelay > 0 {
			time.Sleep(s.cfg.SplitFinishDelay)
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		flusher.Flush()
		return
	}
	// 上游只有在 stream_options.include_usage 时才会吐这一帧 —— 代理必须
	// 自己补上，否则拿不到 token 与缓存数据。
	writeSSE(w, "", map[string]any{
		"id": id, "object": "chat.completion.chunk", "model": model,
		"choices": []any{}, "usage": s.usageBlock(prompt),
	})
	flusher.Flush()
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	flusher.Flush()
}

func (s *Server) responses(w http.ResponseWriter, model string, stream bool, prompt int) {
	usage := map[string]any{
		"input_tokens":  prompt,
		"output_tokens": s.cfg.OutputTokens,
		"input_tokens_details": map[string]any{
			"cached_tokens": s.cachedFor(prompt),
		},
	}
	if !stream {
		writeJSON(w, 200, map[string]any{
			"id": "resp-mock", "object": "response", "model": model,
			"status": "completed",
			"output": []any{map[string]any{"type": "message", "role": "assistant",
				"content": []any{map[string]any{"type": "output_text", "text": "hello from mock"}}}},
			"usage": usage,
		})
		return
	}
	flusher := startSSE(w)
	writeSSE(w, "response.created", map[string]any{
		"type": "response.created", "response": map[string]any{"id": "resp-mock"}})
	flusher.Flush()
	for _, c := range []string{"hello", " from", " mock"} {
		writeSSE(w, "response.output_text.delta", map[string]any{
			"type": "response.output_text.delta", "delta": c})
		flusher.Flush()
		if s.cfg.ChunkDelay > 0 {
			time.Sleep(s.cfg.ChunkDelay)
		}
	}
	writeSSE(w, "response.completed", map[string]any{
		"type":     "response.completed",
		"response": map[string]any{"id": "resp-mock", "usage": usage},
	})
	flusher.Flush()
}

func (s *Server) messages(w http.ResponseWriter, model string, stream bool, prompt int) {
	u := map[string]any{
		"input_tokens":                prompt,
		"output_tokens":               s.cfg.OutputTokens,
		"cache_read_input_tokens":     s.cachedFor(prompt),
		"cache_creation_input_tokens": 0,
	}
	if !stream {
		writeJSON(w, 200, map[string]any{
			"id": "msg-mock", "type": "message", "role": "assistant",
			"model":   model,
			"content": []any{map[string]any{"type": "text", "text": "hello from mock"}},
			"usage":   u,
		})
		return
	}
	flusher := startSSE(w)
	writeSSE(w, "message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{"id": "msg-mock", "type": "message",
			"role": "assistant", "usage": map[string]any{
				"input_tokens": prompt, "cache_read_input_tokens": s.cachedFor(prompt)}}})
	writeSSE(w, "content_block_start", map[string]any{
		"type": "content_block_start", "index": 0,
		"content_block": map[string]any{"type": "text", "text": ""}})
	flusher.Flush()
	for _, c := range []string{"hello", " from", " mock"} {
		writeSSE(w, "content_block_delta", map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "text_delta", "text": c}})
		flusher.Flush()
		if s.cfg.ChunkDelay > 0 {
			time.Sleep(s.cfg.ChunkDelay)
		}
	}
	writeSSE(w, "message_delta", map[string]any{
		"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn"},
		"usage": u})
	writeSSE(w, "message_stop", map[string]any{"type": "message_stop"})
	flusher.Flush()
}

// googleModelFromPath 从 /v1beta/models/{model}:method 里取模型名。
func googleModelFromPath(path string) string {
	const marker = "/models/"
	i := strings.Index(path, marker)
	if i < 0 {
		return ""
	}
	rest := path[i+len(marker):]
	if j := strings.LastIndex(rest, ":"); j >= 0 {
		rest = rest[:j]
	}
	return rest
}

// googleUsageBlock 复刻上游 usageMetadata 的形状（camelCase + opencode 费用块）。
func (s *Server) googleUsageBlock(prompt int) map[string]any {
	oc := map[string]any{"list_cost": 0.0042, "allowance": 0.0021,
		"billing_source": "go"}
	return map[string]any{
		"promptTokenCount":        prompt,
		"cachedContentTokenCount": s.cachedFor(prompt),
		"candidatesTokenCount":    s.cfg.OutputTokens,
		"thoughtsTokenCount":      0,
		"totalTokenCount":         prompt + s.cfg.OutputTokens,
		"cost":                    0,
		"opencode":                oc,
	}
}

func (s *Server) googleGenerate(w http.ResponseWriter, model string, stream bool, prompt int) {
	if !stream {
		writeJSON(w, 200, map[string]any{
			"modelVersion": model,
			"candidates": []any{map[string]any{
				"content": map[string]any{"role": "model", "parts": []any{
					map[string]any{"text": "hello from mock"}}},
				"finishReason": "STOP",
			}},
			"usageMetadata": s.googleUsageBlock(prompt),
		})
		return
	}
	flusher := startSSE(w)
	for _, c := range []string{"hello", " from", " mock"} {
		writeSSE(w, "", map[string]any{
			"modelVersion": model,
			"candidates": []any{map[string]any{
				"content": map[string]any{"role": "model", "parts": []any{
					map[string]any{"text": c}}},
			}},
		})
		flusher.Flush()
		if s.cfg.ChunkDelay > 0 {
			time.Sleep(s.cfg.ChunkDelay)
		}
	}
	writeSSE(w, "", map[string]any{
		"modelVersion": model,
		"candidates": []any{map[string]any{
			"content":      map[string]any{"role": "model", "parts": []any{}},
			"finishReason": "STOP",
		}},
		"usageMetadata": s.googleUsageBlock(prompt),
	})
	flusher.Flush()
}

func (s *Server) googleInteractions(w http.ResponseWriter, model string, stream bool, prompt int) {
	usage := map[string]any{
		"total_tokens":          prompt + s.cfg.OutputTokens,
		"total_input_tokens":    prompt,
		"total_cached_tokens":   s.cachedFor(prompt),
		"total_output_tokens":   s.cfg.OutputTokens,
		"total_thought_tokens":  0,
		"total_tool_use_tokens": 0,
		"cost":                  0,
		"opencode": map[string]any{"list_cost": 0.0042, "allowance": 0.0021,
			"billing_source": "go"},
	}
	if !stream {
		writeJSON(w, 200, map[string]any{
			"id": "int-mock", "object": "interaction", "status": "completed",
			"model":   model,
			"outputs": []any{map[string]any{"type": "text", "text": "hello from mock"}},
			"usage":   usage,
		})
		return
	}
	flusher := startSSE(w)
	writeSSE(w, "interaction.created", map[string]any{
		"event_type": "interaction.created",
		"interaction": map[string]any{"id": "int-mock", "status": "in_progress",
			"object": "interaction", "model": model}})
	flusher.Flush()
	for _, c := range []string{"hello", " from", " mock"} {
		writeSSE(w, "step.delta", map[string]any{
			"event_type": "step.delta", "index": 0,
			"delta": map[string]any{"type": "text", "text": c}})
		flusher.Flush()
		if s.cfg.ChunkDelay > 0 {
			time.Sleep(s.cfg.ChunkDelay)
		}
	}
	writeSSE(w, "interaction.completed", map[string]any{
		"event_type": "interaction.completed",
		"interaction": map[string]any{"id": "int-mock", "status": "completed",
			"object": "interaction", "model": model, "usage": usage}})
	flusher.Flush()
}

// abortAfterFirstChunk 直接接管连接，发响应头和一个 chunk 后断开，不写
// chunked 终止块 —— 客户端读 body 会得到 unexpected EOF，复刻上游中途断流。
func abortAfterFirstChunk(w http.ResponseWriter, id, model string) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		writeErr(w, 500, "hijack unsupported")
		return
	}
	conn, buf, err := hj.Hijack()
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	line := sseLine(map[string]any{
		"id": id, "object": "chat.completion.chunk", "model": model,
		"choices": []any{map[string]any{
			"index": 0, "delta": map[string]any{"content": "partial"},
		}},
	})
	_, _ = buf.WriteString("HTTP/1.1 200 OK\r\n" +
		"Content-Type: text/event-stream\r\n" +
		"Cache-Control: no-cache\r\n" +
		"Transfer-Encoding: chunked\r\n\r\n")
	_, _ = fmt.Fprintf(buf, "%x\r\n%s\r\n", len(line), line)
	_ = buf.Flush()
}

func startSSE(w http.ResponseWriter) http.Flusher {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(200)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
		return f
	}
	return nopFlusher{}
}

type nopFlusher struct{}

func (nopFlusher) Flush() {}

func writeSSE(w io.Writer, event string, payload any) {
	raw, _ := json.Marshal(payload)
	if event != "" {
		_, _ = fmt.Fprintf(w, "event: %s\n", event)
	}
	_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
}

// sseLine 返回一行可直接拼进缓冲的 SSE 数据（不带 event 名），
// 供"一次性写完整段回复"的注入路径使用。
func sseLine(payload any) string {
	raw, _ := json.Marshal(payload)
	return "data: " + string(raw) + "\n\n"
}

func writeJSON(w http.ResponseWriter, code int, payload any) {
	raw, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(raw)))
	w.WriteHeader(code)
	_, _ = w.Write(raw)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": map[string]any{
		"type": "mock_error", "message": msg}})
}

func writeStatus(w http.ResponseWriter, code int, body string) {
	if body == "" {
		body = fmt.Sprintf(`{"error":{"type":"mock_error","message":"injected %d"}}`, code)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
	w.WriteHeader(code)
	_, _ = io.WriteString(w, body)
}

func asList(v any) []any {
	if l, ok := v.([]any); ok {
		return l
	}
	return nil
}
