// Package server 是 HTTP 层：四套协议原样转发 + 面板 API。
package server

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Jayvinz/simple-llm-router/internal/cachediag"
	"github.com/Jayvinz/simple-llm-router/internal/config"
	"github.com/Jayvinz/simple-llm-router/internal/dashboard"
	"github.com/Jayvinz/simple-llm-router/internal/instance"
	"github.com/Jayvinz/simple-llm-router/internal/keypool"
	"github.com/Jayvinz/simple-llm-router/internal/logx"
	"github.com/Jayvinz/simple-llm-router/internal/session"
	"github.com/Jayvinz/simple-llm-router/internal/store"
	"github.com/Jayvinz/simple-llm-router/internal/upstream"
)

// 下游端点 -> 协议名。协议名同时用于记账（requests.protocol）和响应解析。
var endpoints = map[string]string{
	"/v1/chat/completions": "chat",
	"/chat/completions":    "chat",
	"/v1/responses":        "responses",
	"/responses":           "responses",
	"/v1/messages":         "messages",
	"/messages":            "messages",
}

// countTokensEndpoints 是 Anthropic 的"数 token"端点。Claude 客户端每轮都会
// 先调它，但请求不生成、不计费、也没有 usage 结算 —— 单独转发，不进指标库。
var countTokensEndpoints = map[string]bool{
	"/v1/messages/count_tokens": true,
	"/messages/count_tokens":    true,
}

// Server 是全部依赖的汇合点。
type Server struct {
	opts      *config.Options
	store     *store.Store
	keys      *keypool.Pool
	reg       *session.Registry
	diag      *cachediag.Diag
	client    *upstream.Client
	log       *logx.Logger
	catalog   *Catalog
	inst      instance.Info
	access    []string // 下游 /v1/* 访问口令
	admin     []string // 面板 /api/* 管理口令（未配置时沿用 access）
	maxBody   int64    // 单个请求体上限
	dashboard []byte
	started   time.Time
}

// Deps 是构造 Server 需要的全部依赖。
type Deps struct {
	Opts    *config.Options
	Store   *store.Store
	Keys    *keypool.Pool
	Reg     *session.Registry
	Diag    *cachediag.Diag
	Client  *upstream.Client
	Log     *logx.Logger
	Catalog *Catalog
	Inst    instance.Info
}

// New 造一个 server。
func New(d Deps) *Server {
	admin := d.Opts.AdminKeys
	if len(admin) == 0 {
		// 兼容老部署：没单设管理口令时面板沿用下游口令。
		admin = d.Opts.AccessKeys
	}
	maxBody := d.Opts.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = 64 << 20
	}
	return &Server{
		opts: d.Opts, store: d.Store, keys: d.Keys, reg: d.Reg, diag: d.Diag,
		client: d.Client, log: d.Log, catalog: d.Catalog, inst: d.Inst,
		access: d.Opts.AccessKeys, admin: admin, maxBody: maxBody,
		dashboard: dashboard.HTML(), started: time.Now(),
	}
}

// ServeHTTP 是所有请求的入口。
//
// 用一个大 switch 而不是 ServeMux 的路径模式：鉴权规则与路径前缀有关
// （/api/* 受保护、/ 与 /health 放行），集中在一处才能一眼看全。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if rec := recover(); rec != nil {
			// 未捕获的 panic 会让 net/http 直接断开连接，浏览器只看到空的
			// 响应，而服务端连一行日志都没有。原因只进日志，不回给客户端
			// （panic 文本可能带内部路径/结构）。
			s.log.Error("[ERR ] %s %s -> panic: %v", r.Method, r.URL.Path, rec)
			s.writeErr(w, 500, "internal server error", "server_error")
		}
	}()
	// 公网响应统一带基础安全头（面板 HTML 额外加 CSP，见 handleGet）。
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	// 请求体上限：读请求体前包一层 MaxBytesReader，超限时 ReadAll 返回
	// *http.MaxBytesError，由 writeBadJSON 转成 413，避免超大请求打满内存。
	if r.Body != nil && r.Method == http.MethodPost && s.maxBody > 0 {
		r.Body = http.MaxBytesReader(w, r.Body, s.maxBody)
	}
	// 早退路径（404 / 415 / 401）不读请求体，于是连接带着未读数据被关掉。
	// 在 Windows 上那会发 RST 而不是 FIN，客户端有可能连响应都没收到就报
	// ECONNRESET —— 表现成"代理没回话"，而 curl 手测却一切正常（谁先到谁赢
	// 的竞态）。排空再走，成本是一次最多 1MB 的读；但给排空加 5 秒上限，
	// 免得慢速发送请求体的连接把已写完响应的 handler 一直挂住。
	defer func() {
		if r.Body != nil {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(5 * time.Second))
			drainBody(r.Body)
			_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
		}
	}()

	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.handleGet(w, r)
	case http.MethodPost:
		s.handlePost(w, r)
	case http.MethodDelete:
		if suffix, ok := googlePathSuffix(r.URL.Path); ok {
			if !googleSuffixSafe(suffix) {
				s.writeErr(w, 404, "not found", "proxy_error")
				return
			}
			s.handleGoogleTransparent(w, r, suffix)
			return
		}
		s.writeErr(w, 405, "method not allowed", "invalid_request_error")
	default:
		s.writeErr(w, 405, "method not allowed", "invalid_request_error")
	}
}

// drainBody 丢弃请求体剩余内容。上限 1MB：真有人往错路径灌几百 MB 时，
// 不值得为了让连接干净而复读到超时。
func drainBody(body io.Reader) {
	if body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 1<<20))
}

// ---- 鉴权 ----

// bearerToken 从 Authorization 头取出 Bearer 口令；也接受裸口令。
func bearerToken(authHeader string) string {
	raw := strings.TrimSpace(authHeader)
	if len(raw) >= 7 && strings.EqualFold(raw[:7], "bearer ") {
		raw = strings.TrimSpace(raw[7:])
	}
	return raw
}

// matchAny 逐项常量时间比对口令；keys 为空表示该挡鉴权未启用，直接放行。
//
// 逐项比对不提前返回：key 数量是个位数，这点开销可以忽略，但能避免按字节
// 提前返回造成的计时侧信道。
func matchAnyToken(keys []string, token string) bool {
	if len(keys) == 0 {
		return true
	}
	if token == "" {
		return false
	}
	ok := false
	for _, k := range keys {
		if subtle.ConstantTimeCompare([]byte(token), []byte(k)) == 1 {
			ok = true
		}
	}
	return ok
}

func matchAny(keys []string, authHeader string) bool {
	return matchAnyToken(keys, bearerToken(authHeader))
}

// checkToken 比对指定口令表，返回错误信息（空串表示放行）。
func checkToken(keys []string, token, label string) string {
	if len(keys) == 0 {
		return ""
	}
	if token == "" {
		return label + " required: set an Authorization header to Bearer <key>"
	}
	if matchAnyToken(keys, token) {
		return ""
	}
	return "invalid " + label
}

// checkKeys 比对指定口令表，返回错误信息（空串表示放行）。
func checkKeys(keys []string, authHeader, label string) string {
	return checkToken(keys, bearerToken(authHeader), label)
}

// checkAccess 比对下游访问口令（/v1/*）。
//
// 两个概念现在只剩一个：Authorization **只表示访问口令**，上游 key 永远来自
// 服务端 key 池。客户端不能自带上游 key —— 否则 Authorization 在不同场景下
// 含义不同，极易把访问口令错发到上游。
func (s *Server) checkAccess(authHeader string) string {
	return checkKeys(s.access, authHeader, "proxy access key")
}

// checkAdmin 比对面板管理口令（/api/*）。
func (s *Server) checkAdmin(authHeader string) string {
	return checkKeys(s.admin, authHeader, "admin key")
}

// gateAdmin 过面板管理鉴权；不放行时已经写好 401。
//
// 公网部署时 PROXY_ADMIN_KEYS 与 PROXY_ACCESS_KEYS 应分开：下游客户端只该
// 能调 /v1/*，不该能看用量明细或改上游 key 的启停状态。
func (s *Server) gateAdmin(w http.ResponseWriter, r *http.Request) (string, bool) {
	if len(s.admin) == 0 {
		return "default", true
	}
	auth := r.Header.Get("Authorization")
	if errMsg := s.checkAdmin(auth); errMsg != "" {
		s.noteAuthFail(r, errMsg)
		s.writeErr(w, 401, errMsg, "authentication_error")
		return "anonymous", false
	}
	return callerOf(auth), true
}

// healthAuthorized 判断 /health 是否可以回完整内部信息（面板/排查用）。
// 未配置任何口令时（仅本机场景）照旧回全量；配置了口令则只有管理口令能看，
// 匿名探针只拿 {"ok":true}，避免公网泄露路径、PID 与连接池细节。
func (s *Server) healthAuthorized(r *http.Request) bool {
	if len(s.admin) == 0 {
		return true
	}
	return matchAny(s.admin, r.Header.Get("Authorization"))
}

// callerOf 给调用方一个稳定的短标识，用来在指标里分组。
//
// 只做哈希，不存明文 —— 数据库可能被分享或备份，不该带着凭据。
func callerOf(authHeader string) string {
	token := strings.TrimSpace(authHeader)
	if len(token) >= 7 && strings.EqualFold(token[:7], "bearer ") {
		token = strings.TrimSpace(token[7:])
	}
	sum := sha256.Sum256([]byte(token))
	return "caller_" + hex.EncodeToString(sum[:])[:8]
}

// identityHeaders 返回打给上游的客户端身份头（含 User-Agent）的副本。
//
// 默认是 OpenCode CLI 的指纹；配置见 config.ResolveIdentity。返回副本是因为
// 调用方还会往里塞 Authorization / Accept 之类，不能改到共享的配置对象。
func (s *Server) identityHeaders() map[string]string {
	if len(s.opts.ClientHeaders) == 0 {
		return map[string]string{"User-Agent": config.UserAgent}
	}
	out := make(map[string]string, len(s.opts.ClientHeaders))
	for k, v := range s.opts.ClientHeaders {
		out[k] = v
	}
	return out
}

// requireJSONPost 挡住浏览器跨站"简单请求"：
//
//   - Content-Type 必须是 application/json。text/plain 的 POST 不触发 CORS
//     预检，任意网页都能对 127.0.0.1 发出并让代理照常执行（扣费除外还看不
//     到响应）；要求 JSON 后浏览器会先预检，而本代理不返回 CORS 头。
//   - 带 Origin 时必须与本次请求的 Host 同源。非浏览器客户端（curl / SDK）
//     不带 Origin，照常放行；浏览器跨站请求的 Origin 与 Host 不一致，直接
//     拒绝。
//
// 所有 POST 入口（/v1/*、count_tokens、/api/*）共用这一道检查。
func (s *Server) requireJSONPost(w http.ResponseWriter, r *http.Request) bool {
	ctype := strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0])
	if !strings.EqualFold(ctype, "application/json") {
		s.writeErr(w, 415, "POST requires Content-Type: application/json",
			"invalid_request_error")
		return false
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Host == "" ||
			(u.Scheme != "http" && u.Scheme != "https") ||
			!strings.EqualFold(u.Host, r.Host) {
			s.writeErr(w, 403, "cross-origin request rejected", "invalid_request_error")
			return false
		}
	}
	return true
}

// gate 过访问鉴权，返回 (caller, 是否放行)。不放行时已经写好 401。
func (s *Server) gate(w http.ResponseWriter, r *http.Request) (string, bool) {
	if len(s.access) == 0 {
		return "default", true
	}
	auth := r.Header.Get("Authorization")
	if errMsg := s.checkAccess(auth); errMsg != "" {
		s.noteAuthFail(r, errMsg)
		s.writeErr(w, 401, errMsg, "authentication_error")
		return "anonymous", false
	}
	return callerOf(auth), true
}

// noteAuthFail 留一行日志。
//
// 以前这里是完全静默的：客户端拿错口令时，服务端既没有访问日志也没有告警，
// 排查只能从"客户端报 401"反推。只记来源 IP 与路径，口令永远不落日志。
func (s *Server) noteAuthFail(r *http.Request, msg string) {
	ip := "?"
	// 反代（Caddy/CF）会把真实客户端 IP 放进 X-Forwarded-For；这里只用于日志，
	// 不参与任何鉴权决策，被伪造也只影响排查信息。
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		if i := strings.IndexByte(xff, ','); i >= 0 {
			xff = strings.TrimSpace(xff[:i])
		}
		if xff != "" {
			ip = xff
		}
	}
	if ip == "?" {
		if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
			ip = host
		} else if r.RemoteAddr != "" {
			ip = r.RemoteAddr
		}
	}
	s.log.Warn("[AUTH] 401 %s %s from %s: %s", r.Method, r.URL.Path, ip, msg)
}

// ---- 响应 ----

// upstreamRespHeaders 是允许从上游响应回传给下游的头白名单。
//
// 上游 429/503 带的 Retry-After 决定客户端退避节奏；Anthropic 的 request-id
// 与 *-ratelimit-* 是排障与限流观察唯一能拿到的依据。其余头（Content-Type、
// Content-Length、Set-Cookie 等）不接受：Content-Type 由我们按实际 body
// 决定，长度要重新算。
func upstreamRespHeaders(h http.Header) map[string]string {
	if len(h) == 0 {
		return nil
	}
	out := map[string]string{}
	for _, name := range []string{"Retry-After", "request-id", "x-request-id"} {
		if v := strings.TrimSpace(h.Get(name)); v != "" {
			out[name] = v
		}
	}
	for name, vals := range h {
		l := strings.ToLower(name)
		if strings.HasPrefix(l, "anthropic-ratelimit-") ||
			strings.HasPrefix(l, "x-ratelimit-") {
			if v := strings.TrimSpace(strings.Join(vals, ", ")); v != "" {
				out[name] = v
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (s *Server) writeRaw(w http.ResponseWriter, code int, body []byte, ctype string, extra map[string]string) {
	if ctype == "" {
		ctype = "application/json; charset=utf-8"
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Header().Set("Cache-Control", "no-store")
	for k, v := range extra {
		w.Header().Set(k, v)
	}
	w.WriteHeader(code)
	_, _ = w.Write(body)
}

func (s *Server) writeJSON(w http.ResponseWriter, code int, payload any, extra ...map[string]string) {
	body, err := json.Marshal(payload)
	if err != nil {
		body = []byte(`{"error":{"type":"server_error","message":"json encode failed"}}`)
	}
	var hdr map[string]string
	if len(extra) > 0 {
		hdr = extra[0]
	}
	s.writeRaw(w, code, body, "application/json; charset=utf-8", hdr)
}

func (s *Server) writeErr(w http.ResponseWriter, code int, msg, typ string) {
	if typ == "" {
		typ = "proxy_error"
	}
	s.writeJSON(w, code, map[string]any{
		"error": map[string]any{"type": typ, "message": msg},
	})
}

// newRID 生成 10 字符的请求标识（日志与面板上用来对齐同一行）。
func newRID() string {
	var b [5]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%010x", time.Now().UnixNano()&0xffffffffff)
	}
	return hex.EncodeToString(b[:])
}
