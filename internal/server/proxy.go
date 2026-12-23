package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Jayvinz/simple-llm-router/internal/cachediag"
	"github.com/Jayvinz/simple-llm-router/internal/keypool"
	"github.com/Jayvinz/simple-llm-router/internal/logx"
	"github.com/Jayvinz/simple-llm-router/internal/session"
	"github.com/Jayvinz/simple-llm-router/internal/store"
	"github.com/Jayvinz/simple-llm-router/internal/upstream"
	"github.com/Jayvinz/simple-llm-router/internal/usage"
)

// acquireResult 是"这次用哪个上游 key"的结果。
type acquireResult struct {
	Key    string
	Kid    string
	Caller string
	Entry  *keypool.Entry
}

// bodyReadTimeout 是读取请求体的上限。http.Server 只设了 ReadHeaderTimeout
// （不能设全局 ReadTimeout/WriteTimeout：上传大图片与长流式响应都是正常业务），
// 不设这个的话，未认证或已认证的慢速连接只要一点点发 body 就能长期占住
// goroutine 与内存。正常上传 64MB 即使只有 1MB/s 也只需要 64 秒。
const bodyReadTimeout = 120 * time.Second

func armBodyReadDeadline(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(bodyReadTimeout))
}

func clearBodyReadDeadline(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
}

// readJSONBody 读取并解析请求体。数字用 json.Number 保留原始文本，避免大整数
// 经 float64 失真；需要原样转发时由调用方直接使用 raw 字节，不重新序列化。
func readJSONBody(r *http.Request) ([]byte, map[string]any, error) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, nil, err
	}
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	var body map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&body); err != nil {
		return raw, nil, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			err = errors.New("unexpected trailing JSON value")
		}
		return raw, nil, err
	}
	if body == nil {
		return raw, nil, errors.New("body must be a JSON object")
	}
	return raw, body, nil
}

// marshalJSONNoEscape 序列化改写后的请求体。默认的 json.Marshal 会把 < > &
// 转成 \u003c 等转义，改写过的请求体没必要再动这些字节。
func marshalJSONNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// readJSONBodyChecked 在解析失败时已经把 400 写好，返回 ok=false。
// 读体前后加/清读取截止时间：未认证的请求已经在调用它之前被 gate 拦掉，
// 这里挡的是"认证通过但慢慢发 body"的连接。
func readJSONBodyChecked(w http.ResponseWriter, r *http.Request) ([]byte, map[string]any, bool) {
	armBodyReadDeadline(w)
	defer clearBodyReadDeadline(w)
	raw, body, err := readJSONBody(r)
	if err != nil {
		writeBadJSON(w, err)
		return nil, nil, false
	}
	return raw, body, true
}

func writeBadJSON(w http.ResponseWriter, err error) {
	code := 400
	msg := "invalid json: " + err.Error()
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		code = 413
		msg = "request body too large"
	}
	body, _ := json.Marshal(map[string]any{"error": map[string]any{
		"type": "invalid_request_error", "message": msg}})
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = w.Write(body)
}

// pickKey 只从池里挑一个可用 key，不涉及下游鉴权。
func (s *Server) pickKey(sid string) acquireResult {
	if s.keys == nil || s.keys.Len() == 0 {
		return acquireResult{}
	}
	e := s.keys.Pick(sid, nil)
	if e == nil {
		return acquireResult{}
	}
	return acquireResult{Key: e.Key, Kid: e.Kid, Entry: e}
}

// pickUpstreamKey 在鉴权通过后选一个上游 key。ok=false 表示响应已经写好。
//
// 访问鉴权必须由调用方在读请求体、解析、算会话指纹之前完成：否则未认证的
// 请求也能让代理分配内存、算哈希甚至往库里写会话摘要，访问口令挡不住资源
// 消耗。池空时返回 503 而不是 401 —— 这是服务端没配置，不是客户端的问题。
func (s *Server) pickUpstreamKey(w http.ResponseWriter, caller, sid string) (acquireResult, bool) {
	// 对外只说"没可用上游 key"，具体的 key 标签/冷却时间只进日志与面板，
	// 不把池内状态暴露给下游调用方。
	if s.keys == nil || s.keys.Len() == 0 {
		s.writeErr(w, 503, "no upstream key configured", "no_key_available")
		return acquireResult{}, false
	}
	e := s.keys.Pick(sid, nil)
	if e == nil {
		s.log.Warn("[KEY ] all upstream keys unavailable: %s", s.keys.ExhaustedMessage())
		s.writeErr(w, 503, "no upstream key available, retry later", "no_key_available")
		return acquireResult{}, false
	}
	return acquireResult{Key: e.Key, Kid: e.Kid, Caller: caller, Entry: e}, true
}

// forwardTransparent 是透明转发（count_tokens、Google 的 countTokens / models /
// embedContent 等不记账接口）的公共后半段：选 key、过熔断、发上游、把响应
// 原样写回。鉴权、读体、解析与会话 id 由调用方先完成；不写指标库。
func (s *Server) forwardTransparent(w http.ResponseWriter, r *http.Request,
	caller, sid, tag, method, endpoint, breakerKey string,
	payload []byte, proto string) {
	acq, ok := s.pickUpstreamKey(w, caller, sid)
	if !ok {
		return
	}
	breaker := s.client.BreakerFor(breakerKey)
	if allowed, wait := breaker.Allow(); !allowed {
		secs := int(wait.Seconds() + 0.5)
		if secs < 1 {
			secs = 1
		}
		s.writeErr(w, 503, fmt.Sprintf("upstream temporarily unavailable, retry in %ds", secs),
			"upstream_unavailable")
		return
	}
	maxAttempts := 1
	if acq.Entry != nil && s.keys != nil {
		maxAttempts = s.keys.MaxAttemptsForRequest()
	}
	tried := map[string]bool{}
	attempt := 0
	for {
		attempt++
		if acq.Entry != nil {
			tried[acq.Entry.Kid] = true
		}
		headers := s.upstreamHeaders(r, proto, acq.Key, sid, false)
		resp, err := s.client.Do(r.Context(), method, endpoint, payload, headers)
		if err != nil {
			// 下游已经走了：不是上游的问题，不计熔断，也没有必要再写响应。
			if callerCanceled(r, err) {
				breaker.ReleaseProbe()
				return
			}
			s.logUpstreamFailure(tag, err)
			breaker.RecordFailure()
			kind, isTimeout := upstream.IsTimeout(err)
			if isTimeout {
				s.writeErr(w, 504, fmt.Sprintf("upstream %s timeout", kind),
					"upstream_timeout")
			} else {
				s.writeErr(w, 502, "upstream request failed", "upstream_error")
			}
			return
		}
		data, readErr := s.client.ReadAll(resp.Body, s.opts.TimeoutTTFT)
		_ = resp.Body.Close()
		if readErr != nil {
			if callerCanceled(r, readErr) {
				breaker.ReleaseProbe()
				return
			}
			s.logUpstreamFailure(tag, readErr)
			breaker.RecordFailure()
			s.writeErr(w, 502, "upstream response read failed", "upstream_error")
			return
		}
		if resp.Status >= 200 && resp.Status < 300 {
			breaker.RecordSuccess()
			if acq.Entry != nil && s.keys != nil {
				s.keys.Report(acq.Entry, resp.Status, "")
			}
			ctype := resp.Header.Get("Content-Type")
			if ctype == "" {
				ctype = "application/json"
			}
			s.writeRaw(w, resp.Status, data, ctype, upstreamRespHeaders(resp.Header))
			return
		}
		// 非 2xx：与主转发路径同一口径。502/503/504 计入熔断，其余状态码
		// 说明上游活着（key 问题交给 key 池）。坏 key 必须回报，否则这条
		// 透明通道会一直撞同一个 401/429。
		if resp.Status == 502 || resp.Status == 503 || resp.Status == 504 {
			breaker.RecordFailure()
		} else {
			breaker.RecordSuccess()
		}
		errTxt := usage.ExtractError(data)
		if acq.Entry != nil && s.keys != nil {
			state := s.keys.Report(acq.Entry, resp.Status, errTxt)
			if state != "" && isKeyFault(resp.Status) {
				next := s.keys.Pick(sid, tried)
				if next != nil && attempt < maxAttempts {
					s.log.Warn("[KEY ] %s %s(%s) -> %s | status=%d %s", tag,
						acq.Entry.Label, acq.Entry.MaskedValue, next.Label,
						resp.Status, truncate(errTxt, 80))
					acq.Key, acq.Kid, acq.Entry = next.Key, next.Kid, next
					continue
				}
			}
		}
		ctype := resp.Header.Get("Content-Type")
		if ctype == "" {
			ctype = "application/json"
		}
		s.writeRaw(w, resp.Status, data, ctype, upstreamRespHeaders(resp.Header))
		return
	}
}

// preparedRequest 是主转发与 count_tokens 共用的请求前段产物。
type preparedRequest struct {
	raw     []byte
	body    map[string]any
	payload []byte
	model   string
	stream  bool
	google  googleReqInfo
	view    []any
	mod     session.Modalities
	sig     []string
	sid     string
	mlen    int
}

// prepareRequest 读请求体、剥离客户端本地会话字段、校验 body 里的会话覆盖
// 值、计算会话指纹并定键，最后返回要发给上游的 payload（未改写时逐字节原样）。
//
// 主转发路径与 count_tokens 共用这一份逻辑，避免会话字段剥离规则或定键方式
// 改了一边漏了另一边。
func (s *Server) prepareRequest(w http.ResponseWriter, r *http.Request, proto string) (*preparedRequest, bool) {
	raw, body, ok := readJSONBodyChecked(w, r)
	if !ok {
		return nil, false
	}
	// 客户端可在 JSON 体里用 session_id / session 覆盖会话 id。值必须和请求
	// 头里的会话 id 走同一套校验：含换行会让上游请求头非法（Go 的 HTTP 客户端
	// 直接拒发，代理返回 502 并把失败计进熔断器），超长值会撑大内存与指标库。
	// 不合法的覆盖值直接忽略，按指纹定键。
	override, _ := body["session_id"].(string)
	if override == "" {
		override, _ = body["session"].(string)
	}
	override = session.ValidAffinity(override)
	// 两个字段都删掉再转发：留着只会让上游困惑，而它们是客户端本地约定。
	// 只有确实存在时才重新序列化，其余请求原样转发 raw 字节。
	modified := false
	if _, has := body["session_id"]; has {
		delete(body, "session_id")
		modified = true
	}
	if _, has := body["session"]; has {
		delete(body, "session")
		modified = true
	}

	p := &preparedRequest{raw: raw, body: body}
	p.stream, _ = body["stream"].(bool)
	p.model, _ = body["model"].(string)
	if proto == usage.ProtoGoogle {
		suffix, _ := googlePathSuffix(r.URL.Path)
		p.google = parseGoogleRequest(suffix, body, r.URL.Query())
		p.stream = p.google.stream
		if p.google.model != "" {
			p.model = p.google.model
		}
	}
	switch proto {
	case usage.ProtoResponses:
		p.view = session.ResponsesView(body)
	case usage.ProtoMessages:
		p.view = session.MessagesView(body)
	case usage.ProtoGoogle:
		p.view = googleView(p.google.suffix, body)
	default:
		p.view, _ = body["messages"].([]any)
	}
	p.mod = session.ScanModalities(p.view)
	if override != "" {
		p.sid, p.mlen, p.sig = override, -1, nil
	} else {
		p.sig = s.reg.BuildSig(p.view)
		// 客户端声明的会话归属: conv 模式用它定键（纯函数，重启/改写都不换
		// 命名空间）；其余模式忽略它，行为与改动前一致。
		p.sid, p.mlen = s.reg.Resolve(p.sig, p.model, session.Affinity(r.Header))
	}
	p.payload = raw
	if modified {
		payload, mErr := marshalJSONNoEscape(body)
		if mErr != nil {
			s.writeErr(w, 500, "internal error: body marshal failed: "+mErr.Error(),
				"server_error")
			return nil, false
		}
		p.payload = payload
	}
	return p, true
}

// handleCountTokens 透明转发 /v1/messages/count_tokens，不记账。
//
// Claude Code 每轮都会先问一次上下文长度再决定要不要压缩。它走的是 Anthropic
// 的 /messages/count_tokens，与 messages 同一个上游、同一套 key。记进 requests
// 表会让面板多出一堆 prompt=0 的行，把速度和命中率的统计口径搅乱。
func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	// 先过访问鉴权再读 body / 算会话指纹：未认证的请求不该消耗解析与写库。
	caller, ok := s.gate(w, r)
	if !ok {
		return
	}
	prep, ok := s.prepareRequest(w, r, usage.ProtoMessages)
	if !ok {
		return
	}
	endpoint := strings.TrimRight(s.opts.Endpoints.Messages, "/") + "/count_tokens"
	// count_tokens 是 Messages 协议族的一员, 同样需要 anthropic-version。
	s.forwardTransparent(w, r, caller, prep.sid, "count_tokens", "POST", endpoint,
		endpoint, prep.payload, usage.ProtoMessages)
}

// protocolHeaders 是唯一允许从下游透传到上游的请求头白名单。
//
// 为什么必须透传: Messages API 的 anthropic-version 是协议必填项, 缺了严格的
// 上游直接 400 (实测 amr-link 就是这个行为) —— 而 Claude 系客户端每一轮都会带
// 它。anthropic-beta / openai-beta 是功能开关, 丢了不会报错, 只会让新特性静默
// 失效, 更难查。x-goog-api-client 是 Google SDK 的客户端标识, 仅作诊断用。
//
// 为什么只有这几个: Authorization / x-api-key / x-goog-api-key 由服务端持有的
// key 决定, 绝不能让客户端覆盖; Accept / Content-Type / Content-Length /
// User-Agent 由我们自己定, 透传会和上游压缩、流式判定打架。
var protocolHeaders = []string{"anthropic-version", "anthropic-beta", "openai-beta", "x-goog-api-client"}

// anthropicDefaultVersion 是 Messages API 的协议版本常量。
const anthropicDefaultVersion = "2023-06-01"

// isGoogleAPIHost 判断上游是不是 Google 官方 Gemini API。它把 API key 放进
// Authorization: Bearer 会被当成 OAuth 令牌而 401，只认 x-goog-api-key / ?key=。
func isGoogleAPIHost(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "generativelanguage.googleapis.com" ||
		strings.HasSuffix(host, ".googleapis.com")
}

// upstreamHeaders 是打给上游的请求头。
func (s *Server) upstreamHeaders(r *http.Request, proto, key, sid string, stream bool) map[string]string {
	accept := "application/json"
	if stream {
		accept = "text/event-stream, application/json"
	}
	h := map[string]string{
		"Content-Type":    "application/json",
		"Accept":          accept,
		"Accept-Encoding": "identity",
	}
	// Google 官方 API 只认 x-goog-api-key（Bearer 会被当 OAuth 令牌）；OpenCode
	// 网关与通用中转站照旧用 Authorization: Bearer。
	if proto == usage.ProtoGoogle && isGoogleAPIHost(s.opts.Endpoints.Google) {
		h["x-goog-api-key"] = key
	} else {
		h["Authorization"] = "Bearer " + key
	}
	// 客户端身份：默认是 OpenCode CLI 的指纹（UA + x-opencode-client/project），
	// 让上游按它熟悉的样子处理请求。想以本程序自己的身份出现就用
	// --client-identity generic；想任意覆盖就用 --client-ua / --client-header。
	for name, value := range s.identityHeaders() {
		h[name] = value
	}
	for _, name := range protocolHeaders {
		if vs := r.Header.Values(name); len(vs) > 0 {
			if v := strings.TrimSpace(strings.Join(vs, ", ")); v != "" {
				h[name] = v
			}
		}
	}
	// 客户端没带 anthropic-version 时补协议默认值。这个头的取值本来就是固定的
	// 协议常量, 补它不改变语义, 只是把"必定 400"变成"能通" —— 手写 curl 和老
	// SDK 经常漏这一个头。
	if proto == usage.ProtoMessages {
		if _, ok := h["anthropic-version"]; !ok {
			h["anthropic-version"] = anthropicDefaultVersion
		}
	}
	// 会话头：OpenCode 用 x-opencode-session，Command Code Provider API 用
	// CommandCode-Session-Id，值都是本地推出来的稳定会话 id（同一对话跨轮不变）。
	// 通用服务商通常忽略它，但严格校验未知请求头的上游会直接 400，所以按
	// provider 决定发不发。头名由 provider 决定，generic 显式强制时沿用老行为。
	if s.opts.SendSessionHeader {
		name := s.opts.SessionHeaderName
		if name == "" {
			name = "x-opencode-session"
		}
		h[name] = sid
	}
	return h
}

type timing struct {
	prepMs float64
	acqMs  float64
	hdrMs  float64
	genMs  *float64
}

// handleProxy 是四套协议共用的转发主路径。
//
// 各协议的差异只有一处：消息列表怎么取（chat 用 messages，responses 用
// input[]，messages 用 Anthropic 的 content block[]，google 用 Gemini 的
// contents[] / interactions 的 input）。会话识别、缓存诊断、模态统计、记账、
// 重试全部共用。
func (s *Server) handleProxy(w http.ResponseWriter, r *http.Request, proto string) {
	tStart := time.Now()
	// 访问鉴权必须在读 body / 解析 / 算会话指纹之前：否则开了口令后，未认证
	// 的请求仍能让代理分配内存、算哈希，甚至往库里写 conv_prefix。
	var caller string
	var ok bool
	if proto == usage.ProtoGoogle {
		caller, ok = s.gateGoogle(w, r)
	} else {
		caller, ok = s.gate(w, r)
	}
	if !ok {
		return
	}
	prep, ok := s.prepareRequest(w, r, proto)
	if !ok {
		return
	}
	raw, body := prep.raw, prep.body
	stream, model, view, mod := prep.stream, prep.model, prep.view, prep.mod
	sig, sid, mlen := prep.sig, prep.sid, prep.mlen

	// 凭据: 访问鉴权已经在读体之前通过，这里只按会话 id 选上游 key。必须放
	// 在会话 id 之后 —— 负载均衡模式按会话做粘性映射，挑 key 需要 sid。每个
	// 请求独立选，不放全局状态，否则并发时 A 的 key 会被 B 用掉。
	acq, ok := s.pickUpstreamKey(w, caller, sid)
	if !ok {
		return
	}

	// 流式必须显式要 usage，否则拿不到 token / 缓存数据。只有 chat 协议有这个
	// 字段；responses 的用量默认就在终止事件里，塞进去会被上游以"未知参数"拒绝。
	// 放在熔断 Allow 之前：任何可能提前返回的失败都不能占着半开探测名额。
	payload := prep.payload
	if stream && proto == usage.ProtoChat {
		so, _ := body["stream_options"].(map[string]any)
		already := false
		if so != nil {
			if v, ok := so["include_usage"].(bool); ok && v {
				already = true
			}
		}
		if !already {
			if so == nil {
				so = map[string]any{}
			}
			so["include_usage"] = true
			body["stream_options"] = so
			// body 改过，重新序列化覆盖 prepareRequest 里基于旧 body 的 payload。
			var mErr error
			payload, mErr = marshalJSONNoEscape(body)
			if mErr != nil {
				s.writeErr(w, 500, "internal error: body marshal failed: "+mErr.Error(),
					"server_error")
				return
			}
		}
	}

	rid := newRID()
	endpoint := s.endpointFor(proto)
	breakerKey := endpoint
	if proto == usage.ProtoGoogle {
		breakerKey = strings.TrimRight(s.opts.Endpoints.Google, "/")
		endpoint = googleUpstreamURL(s.opts.Endpoints.Google, prep.google.suffix, r.URL.RawQuery)
	}
	breaker := s.client.BreakerFor(breakerKey)
	// 熔断: 上游整体不可用时快速失败，不让每个请求都排队撞满超时。放在 key
	// 已选定之后 —— 面板能看到这条 503，也能正确归账到当时选中的 key。
	// Retry-After 让守规矩的客户端自己退避。
	//
	// 被熔断拒绝的请求不会真正发到上游，因此不能更新缓存诊断基线（否则会把
	// “上一轮时间”刷新成现在，后续本来应归因为空闲过期的场景会被误判成前缀
	// 被破坏）。这里只落一条 503 记录供面板与导出归账。
	if allowed, wait := breaker.Allow(); !allowed {
		retry := int(wait.Seconds() + 0.5)
		if retry < 1 {
			retry = 1
		}
		msg := fmt.Sprintf("upstream temporarily unavailable, retry in %ds", retry)
		t0 := time.Now()
		rowid := s.store.Begin(store.BeginArgs{
			RID: rid, Model: model, Stream: stream, Protocol: proto, SID: sid,
			MatchLen: mlen, ImageCount: mod.Count, AudioCount: mod.AudioCount,
			VideoCount: mod.VideoCount, Modalities: mod.Labels, Caller: acq.Caller,
			KeyID: acq.Kid, Agent: session.AgentType(r.Header),
		})
		s.store.Finish(rowid, store.FinishArgs{Status: 503,
			DurationMs: msSince(t0), Error: msg, KeyID: acq.Kid})
		s.writeJSON(w, 503, map[string]any{"error": map[string]any{
			"type": "upstream_unavailable", "message": msg}},
			map[string]string{"Retry-After": fmt.Sprintf("%d", retry)})
		return
	}

	// 缓存诊断: 与同会话上一轮比对，找出前缀在哪一条分叉。只在能看到完整
	// 消息时有效（override 模式没有 sig，跳过）。关键: 这里传的是**原始字节
	// 指纹**，不是会话指纹 —— 会话指纹会把时间戳归一化掉，恰好掩盖"因为时间
	// 变了所以上游 miss"这个最常见的缓存破坏原因。
	var diag *cachediag.Result
	if len(sig) > 0 && s.diag != nil {
		diag = s.diag.Compare(sid, s.diag.RawSig(view), view, model)
	}

	// 面板上的三个分类标签。口径都是为了拆账"这笔钱花在哪":
	//   agent    —— 客户端声明的形态 (main / subagent / team / compacting)
	//   first    —— 该会话的第一条请求, cached=0 是必然, 不该算 miss
	//   trunc    —— 本轮历史比上轮短 (回退/截断), cached 变小同样正常
	// 三个都在这里算，而不是等请求结束再 UPDATE 补: 一次 INSERT 写完；更要紧
	// 的是 compacting/team 这类请求要跑 20~30 秒，若等 finish 才打标签，面板在
	// 这半分钟里恰好看不到"这条为什么贵"。
	// idle_min 不在这里写：此时还不知道本轮是否真的判成"空闲过期"，只有
	// verdict 落定后（finishDiag）确认 Idle 才写回，避免重启后正常命中的
	// 请求被面板/analyze 误标成"缓存已过期"。
	//
	// 计时：tStart 覆盖"收到请求 -> 准备发往上游"这一段（读体 + 解析 + 会话
	// 识别 + 诊断比对 + 序列化）。它和上游耗时是两回事 —— 排查慢请求时，先要
	// 区分"慢在我们自己"还是"慢在上游"。
	truncated := diag != nil && diag.Truncated
	compressed := diag != nil && diag.Compressed
	rowid := s.store.Begin(store.BeginArgs{
		RID: rid, Model: model, Stream: stream, Protocol: proto, SID: sid,
		MatchLen: mlen, ImageCount: mod.Count, AudioCount: mod.AudioCount,
		VideoCount: mod.VideoCount, Modalities: mod.Labels, Caller: acq.Caller,
		KeyID: acq.Kid, Agent: session.AgentType(r.Header),
		Truncated: truncated, Compressed: compressed,
	})
	t0 := time.Now()
	prepMs := float64(t0.Sub(tStart).Microseconds()) / 1000.0

	if s.opts.Debug() {
		hint := session.LineageHint(r.Header)
		line := fmt.Sprintf("[REQ ] %s %s proto=%s stream=%d msgs=%d chars=%d mod=%s "+
			"sid=%s match=%d caller=%s key=%s prep=%.1fms",
			rid, model, proto, boolInt(stream), len(view), len(raw),
			mod.Labels, truncate(sid, 18), mlen, acq.Caller, acq.Kid, prepMs)
		if hint != "" {
			line += " " + hint
		}
		s.log.Emit(line, logx.LevelDebug)
	}

	maxAttempts := 1
	if acq.Entry != nil && s.keys != nil {
		maxAttempts = s.keys.MaxAttemptsForRequest()
	}
	tried := map[string]bool{}
	var resp *upstream.Response
	var lastErr error
	attempt := 0
	for {
		attempt++
		if acq.Entry != nil {
			tried[acq.Entry.Kid] = true
		}
		resp, lastErr = s.client.Do(r.Context(), "POST", endpoint, payload,
			s.upstreamHeaders(r, proto, acq.Key, sid, stream))
		if lastErr != nil {
			// 下游在等上游响应头期间取消（客户端中断 / 超时断开）。这是客户端
			// 侧的取消，不是上游不可用：不能计入熔断，也不该往已经断开的连接
			// 写 502 —— 以前这里会把一次客户端中断记成 502 context canceled，
			// 还顺手给熔断器记一次失败。unreachable 的 502 只留给真正打不通
			// 或被上游重置的请求。
			if callerCanceled(r, lastErr) {
				// 如果这次恰好是半开状态的探测请求，要把探测名额还回去，
				// 否则熔断器会卡在半开（probe 永远在飞，后续全被拒）。
				breaker.ReleaseProbe()
				s.store.Finish(rowid, store.FinishArgs{Status: 499,
					DurationMs: msSince(t0), Error: "client disconnected",
					KeyID: acq.Kid})
				if s.opts.Debug() {
					s.log.Emit(fmt.Sprintf("[CANCEL] %s 等上游响应头时下游取消, 记 499 不计熔断 | %s",
						rid, describeUpstreamErr(lastErr)), logx.LevelDebug)
				}
				return
			}
			s.logUpstreamFailure(rid, lastErr)
			break
		}
		if resp.Status >= 200 && resp.Status < 300 {
			// 拿到 2xx 响应头不立刻记成功：流式响应可能中途 RST / 流内超时，
			// 非流式也可能读 body 失败。等响应完整结束后由各分支统一
			// noteSuccess() 记账；否则连续流内超时会被下一次的 2xx 响应头
			// 清零 fails，熔断阈值 >1 永远打不开。
			break
		}

		// 非 2xx: 上游错误体通常是 JSON，读完整个 body 后连接可复用。
		detail, readErr := s.client.ReadAll(resp.Body, s.opts.TimeoutTTFT)
		_ = resp.Body.Close()
		if readErr != nil {
			detail = []byte("{}")
		}
		errText := usage.ExtractError(detail)
		// 上游 4xx 的文案基本通用（"check the request parameters"），只看错误
		// 信息定位不到是哪个字段。补一行请求体形状 —— 只记字段名与类型、不记
		// 内容。5xx 是上游自己的问题，打这个没有意义，所以只对 4xx 打。
		if resp.Status >= 400 && resp.Status < 500 {
			s.log.Warn("[BODY] %s status=%d %s", rid, resp.Status,
				usage.BodyShape(body, 5, 12))
		}
		// 502/503/504 是"上游这台现在不行"的信号，计入熔断。其余状态码
		// （含 401/402/403/429 这类 key 问题）说明上游进程是活的、能回话 ——
		// 重置连续失败计数，否则一个 4xx 夹在几次网络抖动之间，会让熔断对一个
		// 其实还活着的上游误开。
		if resp.Status == 502 || resp.Status == 503 || resp.Status == 504 {
			breaker.RecordFailure()
		} else {
			breaker.RecordSuccess()
		}

		if acq.Entry != nil && s.keys != nil {
			state := s.keys.Report(acq.Entry, resp.Status, errText)
			if state != "" && isKeyFault(resp.Status) {
				next := s.keys.Pick(sid, tried)
				if next != nil && attempt < maxAttempts {
					s.log.Warn("[KEY ] %s %s(%s) -> %s | status=%d %s", rid,
						acq.Entry.Label, acq.Entry.MaskedValue, next.Label,
						resp.Status, truncate(errText, 80))
					acq.Key, acq.Kid, acq.Entry = next.Key, next.Kid, next
					// 归属改成真正服务的那一个，否则面板按 key 过滤时会把这次
					// 请求算在被淘汰的 key 头上
					s.store.SetKey(rowid, acq.Kid)
					continue
				}
			}
		}

		s.store.Finish(rowid, store.FinishArgs{Status: resp.Status,
			DurationMs: msSince(t0), Error: errText, KeyID: acq.Kid})
		s.writeRaw(w, resp.Status, detail, "application/json; charset=utf-8",
			upstreamRespHeaders(resp.Header))
		return
	}

	if resp == nil {
		// 超时和"连不上"要分开: 504 让客户端知道是上游慢，502 是打不通。
		// 统一报 502 会把"等太久"伪装成"连不上"，排查时会往网络配置上跑。
		// 给客户端只回简短结论（不带上游域名/内网地址/底层错误），完整原因
		// 记在库和 [ERR ] 日志里（面板管理口令可查）。
		breaker.RecordFailure()
		kind, isTimeout := upstream.IsTimeout(lastErr)
		code := 502
		typ := "upstream_error"
		publicMsg := "upstream request failed"
		storeMsg := "upstream unreachable: " + errText(lastErr)
		if isTimeout {
			code, typ = 504, "upstream_timeout"
			publicMsg = fmt.Sprintf("upstream %s timeout", kind)
			storeMsg = fmt.Sprintf("upstream %s timeout: %v", kind, lastErr)
		}
		s.store.Finish(rowid, store.FinishArgs{Status: code,
			DurationMs: msSince(t0), Error: storeMsg, KeyID: acq.Kid})
		s.writeErr(w, code, publicMsg, typ)
		return
	}

	ctype := resp.Header.Get("Content-Type")
	if ctype == "" {
		ctype = "application/json"
	}
	tim := &timing{prepMs: prepMs, acqMs: resp.AcqMs, hdrMs: resp.HdrMs}
	if s.opts.Debug() {
		conn := "reuse"
		if !resp.Reused {
			conn = "new"
		}
		line := fmt.Sprintf("[UP  ] %s status=%d hdr=%.1fms acq=%.1fms conn=%s",
			rid, resp.Status, resp.HdrMs, resp.AcqMs, conn)
		if resp.Attempts > 1 {
			line += fmt.Sprintf(" tries=%d", resp.Attempts)
		}
		s.log.Emit(line, logx.LevelDebug)
	}

	// -- 非流式（或上游对 stream 请求回了 JSON）--
	if !stream || !strings.Contains(ctype, "event-stream") {
		data, readErr := s.client.ReadAll(resp.Body, s.opts.TimeoutTTFT)
		_ = resp.Body.Close()
		if readErr != nil {
			// 读 body 期间下游取消：上游请求随 ctx 一起被取消，错误的来源是
			// 下游断开而不是上游坏掉。同上，记 499、不计熔断。
			if callerCanceled(r, readErr) {
				breaker.ReleaseProbe()
				s.store.Finish(rowid, store.FinishArgs{Status: 499,
					DurationMs: msSince(t0), Error: "client disconnected",
					KeyID: acq.Kid})
				return
			}
			breaker.RecordFailure()
			if _, isTimeout := upstream.IsTimeout(readErr); isTimeout {
				s.client.Metrics.NoteTimeout("body")
				s.store.Finish(rowid, store.FinishArgs{Status: 504,
					DurationMs: msSince(t0), Error: "upstream body timeout: " + readErr.Error(),
					KeyID: acq.Kid})
				s.logUpstreamFailure(rid, readErr)
				s.writeErr(w, 504, "upstream body timeout", "upstream_timeout")
				return
			}
			s.store.Finish(rowid, store.FinishArgs{Status: 502,
				DurationMs: msSince(t0), Error: "upstream read failed: " + readErr.Error(),
				KeyID: acq.Kid})
			s.logUpstreamFailure(rid, readErr)
			s.writeErr(w, 502, "upstream read failed", "upstream_error")
			return
		}
		el := msSince(t0)
		u := usage.ParseBytes(data, proto)
		// 非流式没有逐字输出，无法分离首字与生成期。口径: TTFT 记为总耗时
		// （拿到完整结果才算"首字"），gen_ms 同样取总耗时 -> 速度 = 输出/总耗时，
		// 这是非流式唯一可解释的吞吐（端到端），会略低于流式纯解码速度。
		ttft, gen := el, el
		s.noteSuccess(breaker, acq, resp.Status)
		s.store.Finish(rowid, store.FinishArgs{Status: resp.Status,
			DurationMs: el, TTFTms: &ttft, GenMs: &gen, Usage: u, KeyID: acq.Kid})
		s.finishDiag(rowid, diag, u, &ttft, el, tim, rid)
		s.writeRaw(w, resp.Status, data, ctype, upstreamRespHeaders(resp.Header))
		return
	}

	// -- 流式: 先把响应头刷给客户端，再逐块转发 --
	for k, v := range upstreamRespHeaders(resp.Header) {
		w.Header().Set(k, v)
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}

	var ttft *float64
	tail := make([]byte, 0, 16384)
	// Anthropic 的 message_start 在流开头，长流里会滑出 16KB 尾窗；单独留
	// 下首段给 usage 解析合并输入/缓存 token（其它协议用不到，不额外占内存）。
	head := make([]byte, 0, 4096)
	probe := make([]byte, 0, 4096)
	seen := false
	// 最后一个"有内容"的行到达的时刻。解码速度的分母用它，而不是请求结束的
	// 时刻：结尾的 finish/[DONE] 帧、下游写阻塞、尾帧合并的 200ms 宽限都不该
	// 算成"模型在吐字"。只到一个内容帧时首尾同刻，解码速度按不可测处理 ——
	// 那种情况上游是把整段攒完一次下发，根本没有可测的吐字窗口。
	lastContentMs := 0.0
	writeErr := error(nil)
	deliveredFinish := false

	// 流式尾帧合并：finish_reason 帧与 [DONE] 若拆成两块到达（实测
	// deepseek-v4.1-flash-eco 相隔约 1ms），而客户端收到 finish_reason 就关流，
	// 逐块写回时第二块会撞上关闭的连接被记成 499。攒到 [DONE] 或 200ms 到期
	// 再写；同时记录“已送达终止帧”，这样即便之后再也写不出去，也能按成功记账。
	const finishCoalesceGrace = 200 * time.Millisecond
	upScan := &sseScanner{proto: proto}
	deliveredScan := &sseScanner{proto: proto}
	classify := func(chunk []byte) (finish, done bool) {
		return upScan.feed(chunk)
	}

	// genMs 是"模型吐字"的实测窗口：首条内容行到末条内容行的间隔。
	// 用结束时刻做终点会把尾帧合并的 200ms 宽限、下游写阻塞都算成生成时间，
	// 而用总耗时减首字又会把 finish/[DONE] 的收尾算进去。只到一个内容帧时
	// 返回 0：上游把整段攒完一次性下发，没有可测的吐字窗口。
	genMs := func() float64 {
		if ttft == nil || lastContentMs <= *ttft {
			return 0
		}
		return lastContentMs - *ttft
	}

	streamErr := s.client.StreamCoalesced(resp.Body, s.opts.TimeoutIdle,
		finishCoalesceGrace, classify, func(chunk []byte) error {
			// 每一块都切行判定"有没有内容"，而不是只在第一块算一次：
			// 首字要第一条有内容的行，末字要最后一条，两者之间的间隔才是
			// 模型真正在吐字的那段时间。
			probe = append(probe, chunk...)
			for {
				idx := indexByte(probe, '\n')
				if idx < 0 {
					break
				}
				line := probe[:idx]
				probe = probe[idx+1:]
				if usage.SSEHasContent(line, proto) {
					now := msSince(t0)
					if ttft == nil {
						v := now
						ttft = &v
					}
					lastContentMs = now
					seen = true
				}
			}
			// 有些实现一整个响应就是一行（没有换行）：超大未闭合行就认定已开始，
			// 免得为了等换行把 TTFT 算到流结束；同时清掉缓冲免得无上限增长。
			// 不清 probe 的正常分支是有意的：一行 JSON 可能跨块到达，半行开头没有
			// "data:"，下一块续上时若不保留前半段就会被判成"没内容"。
			if len(probe) > (1 << 20) {
				if !seen {
					v := msSince(t0)
					ttft = &v
					lastContentMs = v
					seen = true
				}
				probe = probe[:0]
			}
			if _, err := w.Write(chunk); err != nil {
				writeErr = err
				return err
			}
			// tail 只收“确实写给客户端”的字节，usage 解析不能把写失败的那块算进去。
			tail = append(tail, chunk...)
			if len(tail) > 16384 {
				tail = append(tail[:0], tail[len(tail)-16384:]...)
			}
			if proto == usage.ProtoMessages && len(head) < 16384 {
				n := 16384 - len(head)
				if len(chunk) < n {
					n = len(chunk)
				}
				head = append(head, chunk[:n]...)
			}
			if term, _ := deliveredScan.feed(chunk); term {
				deliveredFinish = true
			}
			if flusher != nil {
				flusher.Flush()
			}
			return nil
		})
	_ = resp.Body.Close()

	switch {
	case writeErr != nil || r.Context().Err() != nil:
		// 终止帧已经完整写给客户端：客户端侧这次请求是成功的。常见于客户端
		// 收到 finish_reason 就立即关流、不等 data: [DONE]（WorkBuddy 即是如此）。
		// 若仍记 499，成功率被污染且 usage/tokens 会丢成 0。
		if deliveredFinish {
			endMs := msSince(t0)
			gen := genMs()
			u := usage.ScanStreamUsage(head, tail, proto)
			s.noteSuccess(breaker, acq, resp.Status)
			s.store.Finish(rowid, store.FinishArgs{Status: resp.Status,
				DurationMs: endMs, TTFTms: ttft, GenMs: &gen, Usage: u, KeyID: acq.Kid})
			tim.genMs = &gen
			s.finishDiag(rowid, diag, u, ttft, endMs, tim, rid)
			s.log.Emit(fmt.Sprintf("[DONE] %s 终止帧已送达, 客户端提前关流按成功记 (in=%d out=%d)",
				rid, u.PromptTokens, u.OutputTokens), logx.LevelDebug)
			return
		}
		// 下游中途断开时这次探测没有拿到上游结论，把半开探测名额还回去，
		// 否则熔断器会卡在半开（probing 永远为 true）。
		breaker.ReleaseProbe()
		// Windows 上客户端中途关连接抛的是 connection abort（WinError 10053），
		// 不显式归到 499 就会被记成上游的 200 —— 把"用户取消"算成"成功"，
		// 污染成功率、token 与费用统计。
		s.store.Finish(rowid, store.FinishArgs{Status: 499,
			DurationMs: msSince(t0), TTFTms: ttft, Error: "client disconnected",
			KeyID: acq.Kid})
		return
	case errors.Is(streamErr, upstream.ErrIdle):
		// 流内 idle 超时: 上游超过 IdleTimeout 一个字节都没吐。没拿到完整响应，
		// 不能算成功；也不能算客户端取消。
		s.client.Metrics.NoteTimeout("idle")
		breaker.RecordFailure()
		s.store.Finish(rowid, store.FinishArgs{Status: 504,
			DurationMs: msSince(t0), TTFTms: ttft,
			Error: "upstream stream idle timeout", KeyID: acq.Kid})
		// 头已经发出去了，补一条 SSE error 帧让客户端知道是超时而不是正常结束；
		// handler 返回后 net/http 会补上终止块并关闭这条流。
		writeStreamError(w, flusher, "upstream stream idle timeout")
		return
	case streamErr != nil:
		// 响应头到了（2xx）但流在中途被上游 RST / 读失败：这不是成功，按
		// 502 记账并计入熔断，否则连续流内失败会被统计成成功、熔断也打不开。
		breaker.RecordFailure()
		s.store.Finish(rowid, store.FinishArgs{Status: 502,
			DurationMs: msSince(t0), TTFTms: ttft,
			Error: "stream aborted: " + streamErr.Error(), KeyID: acq.Kid})
		// 头已经发出去了，只能在流里补一个错误帧让客户端知道原因。
		writeStreamError(w, flusher, "proxy stream aborted")
		return
	}

	endMs := msSince(t0)
	// 流式: 解码速度的分母是"首条内容行到末条内容行"的实测窗口（见 genMs）。
	// 不钳位: 除以 0 的风险已经在 Finish 里按 minGenMsForTPS 处理，如实记录
	// 让 0.4ms 在数据里就长得像 0.4ms。
	gen := genMs()
	u := usage.ScanStreamUsage(head, tail, proto)
	s.noteSuccess(breaker, acq, resp.Status)
	s.store.Finish(rowid, store.FinishArgs{Status: resp.Status,
		DurationMs: endMs, TTFTms: ttft, GenMs: &gen, Usage: u, KeyID: acq.Kid})
	tim.genMs = &gen
	s.finishDiag(rowid, diag, u, ttft, endMs, tim, rid)
}

// noteSuccess 在响应完整结束后才记成功：key 的"待验证"转正与熔断器
// RecordSuccess 都推迟到这一刻。响应头到达就记成功会让中途失败的上游在
// 下一次请求里被当成健康节点。
func (s *Server) noteSuccess(breaker *upstream.Breaker, acq acquireResult, status int) {
	if acq.Entry != nil && s.keys != nil {
		s.keys.Report(acq.Entry, status, "")
	}
	breaker.RecordSuccess()
}

// writeStreamError 在已经发出 200 的 SSE 流里补一个错误帧并刷新。
func writeStreamError(w http.ResponseWriter, flusher http.Flusher, msg string) {
	payload, _ := json.Marshal(map[string]any{"error": map[string]any{
		"type": "upstream_error", "message": msg}})
	_, _ = w.Write(append(append([]byte("data: "), payload...), []byte("\n\n")...))
	if flusher != nil {
		flusher.Flush()
	}
}

func (s *Server) endpointFor(proto string) string {
	switch proto {
	case usage.ProtoResponses:
		return s.opts.Endpoints.Responses
	case usage.ProtoMessages:
		return s.opts.Endpoints.Messages
	}
	return s.opts.Endpoints.Chat
}

// isKeyFault 判断这个状态码是不是"这个 key 的问题"。
//
// 只有这四种能归因到 key；其余（405/5xx/网络错误）不该动 key 的状态，否则
// 上游抖一下就把所有 key 判死。
func isKeyFault(status int) bool {
	return status == 401 || status == 402 || status == 403 || status == 429
}

// callerCanceled 判断这次上游失败是不是"下游已经走了"造成的。
//
// 下游断开（或它自己的超时到期）时 net/http 会取消请求 ctx，正在进行的
// Do 或读 body 随之返回 context canceled / 连接写错误。它不是上游不可用：
// 既不能计入熔断，也不该再往已断开的连接回 502。
func callerCanceled(r *http.Request, err error) bool {
	return r.Context().Err() != nil || errors.Is(err, context.Canceled)
}

// describeUpstreamErr 把 Do 的失败渲染成一行可排查的诊断：
//
//	conn=reuse acq=0.2ms total=252.0ms err=...（复用池里的空闲连接）
//	conn=new   acq=20.0ms total=252.0ms err=...（新建连接后失败）
//	conn=none  stage=tls total=5000.0ms err=...（还没拿到连接就失败了：
//	           stage=proxy_dial 连不上本地代理 / proxy_connect 代理 CONNECT
//	           握手失败 / tls 到目标 TLS 握手被断开 / dial 直连建连失败）
//
// conn=reuse 尤其重要：复用的空闲连接在等响应头时 EOF 通常是网关/对端把它
// 悄悄回收了，和"上游进程挂了"的处置完全不同。tries>1 表示建连阶段失败后
// 重试过若干次。
func describeUpstreamErr(err error) string {
	var re *upstream.RequestError
	if !errors.As(err, &re) {
		return fmt.Sprintf("conn=unknown err=%v", err)
	}
	tries := ""
	if re.Attempts > 1 {
		tries = fmt.Sprintf(" tries=%d", re.Attempts)
	}
	switch {
	case re.GotConn && re.Reused:
		return fmt.Sprintf("conn=reuse acq=%.1fms total=%.1fms%s err=%v",
			re.ConnMs, re.ElapsedMs, tries, err)
	case re.GotConn:
		return fmt.Sprintf("conn=new acq=%.1fms total=%.1fms%s err=%v",
			re.ConnMs, re.ElapsedMs, tries, err)
	default:
		stage := re.Stage
		if stage == "" {
			stage = "unknown"
		}
		return fmt.Sprintf("conn=none stage=%s total=%.1fms%s err=%v",
			stage, re.ElapsedMs, tries, err)
	}
}

// logUpstreamFailure 在上游连接 / 等响应头失败时留一行日志。
// 这条路径以前只写库、不打日志，事后只能在指标里看到一条 502，看不到失败
// 发生在建连、复用还是等响应头，也看不到耗时。
func (s *Server) logUpstreamFailure(tag string, err error) {
	s.log.Warn("[ERR ] %s upstream request failed %s", tag, describeUpstreamErr(err))
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func msSince(t time.Time) float64 {
	return float64(time.Since(t).Microseconds()) / 1000.0
}

func errText(err error) string {
	if err == nil {
		return "unknown"
	}
	return err.Error()
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func indexByte(b []byte, c byte) int {
	for i := 0; i < len(b); i++ {
		if b[i] == c {
			return i
		}
	}
	return -1
}

// sseScanner 在任意分块的字节流上按行识别 SSE 控制帧（终止帧 / [DONE]）。
// 行可能被拆到两块里，所以未完成的行留在 buf 里等下一块。
type sseScanner struct {
	proto string
	buf   []byte
}

// feed 追加一块数据，返回这一块里是否出现了终止帧、是否出现了 [DONE]。
func (s *sseScanner) feed(chunk []byte) (terminal, done bool) {
	s.buf = append(s.buf, chunk...)
	for {
		i := bytes.IndexByte(s.buf, '\n')
		if i < 0 {
			break
		}
		line := bytes.TrimRight(s.buf[:i], "\r")
		s.buf = s.buf[i+1:]
		if usage.SSEIsDone(line) {
			done = true
			continue
		}
		if usage.SSEIsTerminal(line, s.proto) {
			terminal = true
		}
	}
	// 上游一直不给换行（异常实现）时别把内存撑爆；这不是正常 SSE，丢掉即可。
	if len(s.buf) > 1<<20 {
		s.buf = s.buf[:0]
	}
	return terminal, done
}
