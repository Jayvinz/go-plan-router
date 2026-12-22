package server

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/Jayvinz/simple-llm-router/internal/session"
	"github.com/Jayvinz/simple-llm-router/internal/usage"
)

// Google 原生 v1beta 的下游入口。
//
// 规范入口是 /v1beta/...（与 /v1/... 一样隐藏上游的 provider 段）；同时接受
// /google/v1beta/... 这个与上游同形的别名，方便把上游 base 直接换成本代理。
const (
	googlePrefix      = "/v1beta"
	googlePrefixAlias = "/google/v1beta"
)

// googlePathSuffix 识别 Google 原生路由，返回要拼到上游根地址后的后缀。
//
// 例如 /v1beta/models/gemini-4-argon:generateContent -> /models/gemini-4-argon:generateContent。
func googlePathSuffix(path string) (string, bool) {
	for _, prefix := range []string{googlePrefix, googlePrefixAlias} {
		if path == prefix {
			return "/", true
		}
		if strings.HasPrefix(path, prefix+"/") {
			return path[len(prefix):], true
		}
	}
	return "", false
}

// googleSuffixSafe 挡住路径穿越。上游根地址是固定的，后缀来自客户端路径，
// 不允许 .. / . 段把请求带出 google/v1beta 之外。
func googleSuffixSafe(suffix string) bool {
	if suffix == "" || suffix[0] != '/' {
		return false
	}
	for _, seg := range strings.Split(suffix, "/") {
		if seg == ".." || seg == "." {
			return false
		}
	}
	return true
}

type googleReqInfo struct {
	suffix string
	model  string
	method string
	stream bool
}

// parseGoogleRequest 从路径与请求体里取出模型、方法与是否流式。
//
// generateContent / streamGenerateContent 的模型与方法在路径里
// （models/{model}:method），interactions 的模型在 body.model 里、流式由
// body.stream 决定；alt=sse 也视为流式。
func parseGoogleRequest(suffix string, body map[string]any, q url.Values) googleReqInfo {
	info := googleReqInfo{suffix: suffix}
	if strings.HasPrefix(suffix, "/models/") {
		rest := suffix[len("/models/"):]
		if i := strings.LastIndex(rest, ":"); i >= 0 {
			info.model = rest[:i]
			info.method = rest[i+1:]
		} else {
			info.model = rest
		}
		info.stream = info.method == "streamGenerateContent"
	} else if suffix == "/interactions" || strings.HasPrefix(suffix, "/interactions/") {
		info.method = "interactions"
		if body != nil {
			info.model, _ = body["model"].(string)
			info.stream, _ = body["stream"].(bool)
		}
		if !info.stream && q != nil && q.Get("alt") == "sse" {
			info.stream = true
		}
	} else {
		info.method = strings.TrimPrefix(suffix, "/")
		if body != nil {
			info.model, _ = body["model"].(string)
			info.stream, _ = body["stream"].(bool)
		}
		if !info.stream && q != nil && q.Get("alt") == "sse" {
			info.stream = true
		}
	}
	if info.model == "" && body != nil {
		info.model, _ = body["model"].(string)
	}
	return info
}

// googleIsGeneration 判断这个 Google 路径是不是需要记账的生成调用。
// countTokens / embedContent / models 列表等走透明转发、不进指标库，免得
// 面板里出现一堆 prompt=0 的行（与 Anthropic count_tokens 同一口径）。
func googleIsGeneration(suffix string) bool {
	if suffix == "/interactions" {
		return true
	}
	if strings.HasPrefix(suffix, "/models/") {
		rest := suffix[len("/models/"):]
		if i := strings.LastIndex(rest, ":"); i >= 0 {
			switch rest[i+1:] {
			case "generateContent", "streamGenerateContent":
				return true
			}
		}
	}
	return false
}

// googleUpstreamURL 拼出上游完整 URL。查询串原样保留（alt=sse 必须留着），
// 但客户端用来鉴权的 key 参数会被剥掉，不发给上游。
func googleUpstreamURL(base, suffix, rawQuery string) string {
	base = strings.TrimRight(base, "/")
	u, err := url.Parse(base)
	if err != nil {
		return base + suffix
	}
	u.Path = strings.TrimRight(u.Path, "/") + suffix
	u.RawPath = ""
	if rawQuery != "" {
		if q, err := url.ParseQuery(rawQuery); err == nil {
			q.Del("key")
			u.RawQuery = q.Encode()
		} else {
			// ParseQuery 失败（非法 % 转义、分号分隔等）时不能原样转发：
			// 那会把客户端用来鉴权的 ?key= 一起带给上游。逐段过滤。
			u.RawQuery = stripQueryKey(rawQuery)
		}
	}
	return u.String()
}

// stripQueryKey 从原始查询串里删掉 key 参数，只在 ParseQuery 解析失败时兜底。
// 宁可保留畸形参数，也不能把访问口令转发出去。
func stripQueryKey(rawQuery string) string {
	parts := strings.Split(rawQuery, "&")
	kept := parts[:0]
	for _, part := range parts {
		name, _, _ := strings.Cut(part, "=")
		if decoded, err := url.QueryUnescape(name); err == nil && decoded == "key" {
			continue
		}
		kept = append(kept, part)
	}
	return strings.Join(kept, "&")
}

// googleView 选对应的请求投影（会话识别 / 缓存诊断 / 模态统计共用）。
func googleView(suffix string, body map[string]any) []any {
	if strings.HasPrefix(suffix, "/interactions") {
		return session.InteractionsView(body)
	}
	return session.GoogleView(body)
}

// gateGoogle 是 Google 原生入口的访问鉴权。
//
// Gemini SDK / @ai-sdk/google 把 key 放在 x-goog-api-key 头里，curl 习惯用
// ?key=；这里三种写法都认（Authorization: Bearer、x-goog-api-key、query key），
// 但都只用于本机比对，绝不会透传到上游。
func (s *Server) gateGoogle(w http.ResponseWriter, r *http.Request) (string, bool) {
	if len(s.access) == 0 {
		return "default", true
	}
	token := bearerToken(r.Header.Get("Authorization"))
	if token == "" {
		token = strings.TrimSpace(r.Header.Get("x-goog-api-key"))
	}
	if token == "" {
		token = strings.TrimSpace(r.URL.Query().Get("key"))
	}
	if errMsg := checkToken(s.access, token, "proxy access key"); errMsg != "" {
		s.noteAuthFail(r, errMsg)
		s.writeErr(w, 401, errMsg, "authentication_error")
		return "anonymous", false
	}
	return callerOf(token), true
}

// handleGoogleTransparent 透明转发不记账的 Google 原生调用（countTokens、
// embeddings、interactions 的查询/取消、models 列表等）。不写指标库，但同样
// 走 key 池、熔断、身份头与会话头。
func (s *Server) handleGoogleTransparent(w http.ResponseWriter, r *http.Request, suffix string) {
	caller, ok := s.gateGoogle(w, r)
	if !ok {
		return
	}
	var raw []byte
	var body map[string]any
	if r.Method == http.MethodPost {
		armBodyReadDeadline(w)
		defer clearBodyReadDeadline(w)
		var err error
		raw, body, err = readJSONBody(r)
		if err != nil {
			writeBadJSON(w, err)
			return
		}
	}
	info := parseGoogleRequest(suffix, body, r.URL.Query())
	var view []any
	if body != nil {
		view = googleView(suffix, body)
	}
	sig := s.reg.BuildSig(view)
	sid, _ := s.reg.Resolve(sig, info.model, session.Affinity(r.Header))
	endpoint := googleUpstreamURL(s.opts.Endpoints.Google, suffix, r.URL.RawQuery)
	breakerKey := strings.TrimRight(s.opts.Endpoints.Google, "/")
	s.forwardTransparent(w, r, caller, sid, "google", r.Method, endpoint, breakerKey,
		raw, usage.ProtoGoogle)
}
