package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Jayvinz/simple-llm-router/internal/config"
	"github.com/Jayvinz/simple-llm-router/internal/usage"
)

// floatQuery 读一个浮点查询参数，坏了就用默认值。
func floatQuery(r *http.Request, name string, def float64) float64 {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return def
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return def
	}
	return v
}

func intQuery(r *http.Request, name string, def int) int {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return v
}

// instanceInfo 是面板与 /health 上那份实例身份。
func (s *Server) instanceInfo() map[string]any {
	return map[string]any{
		"name":    s.inst.Name,
		"dir":     s.inst.Dir,
		"pid":     s.inst.PID,
		"port":    s.inst.Port,
		"host":    s.inst.Host,
		"started": s.inst.Started,
		"version": s.inst.Version,
		"up_s":    int(time.Since(s.started).Seconds()),
	}
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path

	// Google 原生 v1beta 的 GET（models 列表、interactions 查询等）透明转发。
	// 放在 /api/* 之前：这些路径不属于面板，只认下游访问口令。
	if suffix, ok := googlePathSuffix(path); ok {
		if !googleSuffixSafe(suffix) {
			s.writeErr(w, 404, "not found", "proxy_error")
			return
		}
		s.handleGoogleTransparent(w, r, suffix)
		return
	}

	// /api/* 受面板管理鉴权保护（PROXY_ADMIN_KEYS；未设时沿用下游口令）。
	// / 和 /index.html 放行 —— 那只是静态页面，不含数据；如果连页面都 401，
	// 浏览器就没有机会弹出输入口令的框了。
	// /health 不强制鉴权，但配置了口令后匿名只拿 {"ok":true}（见下）。
	if strings.HasPrefix(path, "/api/") {
		if _, ok := s.gateAdmin(w, r); !ok {
			return
		}
	}

	switch path {
	case "/", "/index.html":
		// 页面是单文件内联脚本/样式，CSP 允许 inline；外部资源一律禁止。
		s.writeRaw(w, 200, s.dashboard, "text/html; charset=utf-8", map[string]string{
			"Content-Security-Policy": "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'",
		})
		return

	case "/health":
		// 存活探针要能秒回且不带鉴权，所以匿名只回 ok + app 标识；
		// 配置开口令后，路径 / PID / 连接池这些内部信息只给带管理口令的请求看。
		// app 字段是端口探查认"自己人"的公共标识（不敏感，开鉴权后也要有）：
		// 以前靠 pool 字段识别，配了口令的实例反而认不出来。
		if !s.healthAuthorized(r) {
			s.writeJSON(w, 200, map[string]any{"ok": true, "app": config.AppName})
			return
		}
		// 只回本进程的真实状态，不打上游 —— 探针要能秒回。
		s.writeJSON(w, 200, map[string]any{
			"ok":       true,
			"app":      config.AppName,
			"sessions": s.reg.Size(),
			"pool":     s.client.Stats(s.opts.Endpoints.Chat),
			"db":       s.store.Path(),
			"instance": s.instanceInfo(),
		})
		return

	case "/api/summary":
		sum := s.store.Summary(floatQuery(r, "hours", 24), r.URL.Query().Get("model"))
		stats := s.reg.Stats()
		sum.Sessions = stats["sessions"]
		sum.NewSessions = stats["new_sessions"]
		sum.Reused = stats["reused"]
		sum.Recovered = stats["recovered"]
		// 连接池指标放在这里而不是新开接口：面板本来就每秒拉一次 summary。
		sum.Pool = s.client.Stats(s.opts.Endpoints.Chat)
		sum.Instance = s.instanceInfo()
		s.writeJSON(w, 200, sum)
		return

	case "/api/breakdown":
		s.writeJSON(w, 200, s.store.Breakdown(floatQuery(r, "hours", 24)))
		return

	case "/api/callers":
		s.writeJSON(w, 200, s.store.Callers(floatQuery(r, "hours", 24)))
		return

	case "/api/periods":
		s.writeJSON(w, 200, s.store.Periods(r.URL.Query().Get("model")))
		return

	case "/api/cache-report":
		rep := s.diag.Report()
		rep["recent"] = s.diag.Recent(40)
		s.writeJSON(w, 200, rep)
		return

	case "/api/requests":
		// 分页: limit + offset，时间范围也在这里生效。总数走响应头
		// X-Total-Count —— 不改"返回一个数组"的老契约。
		limit := intQuery(r, "limit", 200)
		offset := intQuery(r, "offset", 0)
		hours := floatQuery(r, "hours", 0)
		model := r.URL.Query().Get("model")
		status := r.URL.Query().Get("status")
		keyID := r.URL.Query().Get("key")
		// 只认 ok / err。别的值（比如有人想当然写成 status=200）必须报错 ——
		// 静默忽略会让人拿到"没过滤的全量数据"却以为过滤器坏了，比报错难查得多。
		switch status {
		case "", "ok", "err":
		default:
			s.writeErr(w, 400,
				"status 只接受 ok / err（留空表示不过滤），收到: "+status,
				"invalid_request_error")
			return
		}
		rows := s.store.Requests(limit, model, status, keyID, hours, offset)
		total := s.store.CountRequests(model, status, keyID, hours)
		s.writeJSON(w, 200, rows, map[string]string{"X-Total-Count": strconv.Itoa(total)})
		return

	case "/api/keys":
		s.writeJSON(w, 200, s.keyPanel(floatQuery(r, "hours", 24)))
		return

	case "/api/models":
		s.writeJSON(w, 200, s.store.Models())
		return

	case "/api/export.csv":
		// 直接流式写响应体，不把整张表读进内存再拼接（hours=8760 时可能是
		// 几十万行）。面板那边用 afetch 取 blob 下载，能自动带管理口令。
		name := time.Now().Format("opencode-20060102-150405.csv")
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
		w.WriteHeader(200)
		if err := s.store.WriteCSV(w, floatQuery(r, "hours", 24),
			r.URL.Query().Get("key")); err != nil {
			s.log.Warn("[API ] export.csv 写出失败: %v", err)
		}
		return
	}

	if strings.HasPrefix(path, "/v1/models") {
		s.handleModels(w, r)
		return
	}

	s.writeErr(w, 404, "not found", "proxy_error")
}

// keyPanel 是 key 状态 + 用量，面板 /api/keys 的数据源。
//
// 只统计池里的 key。老库里可能残留 caller_* 行（旧版允许客户端自带上游 key
// 时留下的），它们不属于任何池 key，不会出现在这里。
func (s *Server) keyPanel(hours float64) map[string]any {
	if s.keys == nil {
		return map[string]any{"mode": "serial", "count": 0, "available": 0,
			"keys": []any{}}
	}
	views := s.keys.Snapshot()
	byKid := make(map[string]int, len(views))
	available := 0
	for i := range views {
		byKid[views[i].Kid] = i
		if views[i].Available {
			available++
		}
	}
	for _, st := range s.store.KeyStats(hours) {
		idx, ok := byKid[st.KeyID]
		if !ok {
			continue
		}
		v := &views[idx]
		v.Total, v.OK = st.Total, st.OK
		v.OutputTokens, v.CacheRate = st.OutputTokens, st.CacheRate
		v.AllowanceUSD = st.AllowanceUSD
		if st.LastTS != nil {
			v.LastTS = *st.LastTS
		}
	}
	return map[string]any{
		"mode":      string(s.keys.Mode()),
		"count":     len(views),
		"available": available,
		"keys":      views,
	}
}

// handleModels 拉上游模型列表；上游不可用或熔断时回本地缓存。
//
// 列模型不花钱，没必要因为上游不可用就连模型列表都拿不到。真正花钱的
// /v1/chat/completions 才会明确返回 503。
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	// 先过访问鉴权。口令错就直接 401 —— 否则未授权的人虽然拿不到上游数据，
	// 却能读走本地缓存的模型目录，等于泄露了一份账户信息。
	if len(s.access) > 0 {
		if _, ok := s.gate(w, r); !ok {
			return
		}
	}
	breaker := s.client.BreakerFor(s.opts.Endpoints.Models)
	// 先选 key 再拿熔断探测名额。反过来（先 Allow 再 pickKey）时，如果池里
	// 没有可用 key，代码会跳过上游请求直接回本地缓存，探测名额永远不释放，
	// 熔断器卡死在 half_open+probing，之后所有请求都 503 直到重启。
	key := ""
	if e := s.pickKey("").Entry; e != nil {
		key = e.Key
	}
	if key != "" {
		if allowed, _ := breaker.Allow(); allowed {
			headers := map[string]string{
				"Authorization":   "Bearer " + key,
				"Accept":          "application/json",
				"Accept-Encoding": "identity",
			}
			for name, value := range s.identityHeaders() {
				headers[name] = value
			}
			resp, err := s.client.Do(r.Context(), "GET", s.opts.Endpoints.Models, nil, headers)
			if err == nil {
				data, readErr := s.client.ReadAll(resp.Body, s.opts.TimeoutTTFT)
				_ = resp.Body.Close()
				if readErr != nil {
					// 读 body 失败不能落进下面的"2xx 即成功"分支。
					if callerCanceled(r, readErr) {
						breaker.ReleaseProbe()
					} else {
						breaker.RecordFailure()
					}
				} else if resp.Status >= 200 && resp.Status < 300 {
					var payload struct {
						Data []map[string]any `json:"data"`
					}
					if json.Unmarshal(data, &payload) == nil {
						s.store.UpsertModels(payload.Data)
						breaker.RecordSuccess()
						s.writeRaw(w, 200, data, "application/json; charset=utf-8", nil)
						return
					}
					// 2xx 但 body 不是预期 JSON：上游活着，只是目录读不了。
					breaker.RecordSuccess()
				} else if resp.Status == 502 || resp.Status == 503 || resp.Status == 504 {
					// 口径和 POST 路径一致：5xx 说明这台上游现在不行，计入熔断；
					// 4xx（含 key 无效/限流）说明它活着、能回话，反而要重置连续失败，
					// 否则一个 4xx 夹在几次抖动之间就会误开。
					breaker.RecordFailure()
				} else {
					breaker.RecordSuccess()
				}
			} else if !callerCanceled(r, err) {
				// 连不上 / 超时 -> 上游确实不健康。
				// 下游自己取消的那一次不算，不能让它给熔断器记失败。
				breaker.RecordFailure()
			} else {
				breaker.ReleaseProbe()
			}
		}
	}
	cached := s.store.Models()
	s.writeJSON(w, 200, map[string]any{"object": "list", "data": cached})
}

func (s *Server) handlePost(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path

	// /api/* 与 GET 侧同样受面板管理鉴权保护。这个分支必须放在 sync-models
	// 之前 —— 否则未授权的人也能触发一次上游同步，既泄露账户信息，又消耗额度。
	if strings.HasPrefix(path, "/api/") {
		if _, ok := s.gateAdmin(w, r); !ok {
			return
		}
	}
	// 所有 POST 入口统一防跨站简单请求（Content-Type 必须 JSON，Origin 必须
	// 同源）。/api/sync-models 以前只看 gateAdmin，第三方页面可以用 text/plain
	// 不发预检就触发上游同步；/v1/* 与 count_tokens 更是能直接盗刷额度。
	if !s.requireJSONPost(w, r) {
		return
	}

	switch path {
	case "/api/keys":
		s.handleSetKey(w, r)
		return
	case "/api/sync-models":
		n, errText := s.catalog.Sync("")
		s.writeJSON(w, 200, map[string]any{
			"ok": n > 0, "count": n, "error": errText,
		})
		return
	}

	if suffix, ok := googlePathSuffix(path); ok {
		if !googleSuffixSafe(suffix) {
			s.writeErr(w, 404, "not found", "proxy_error")
			return
		}
		if googleIsGeneration(suffix) {
			s.handleProxy(w, r, usage.ProtoGoogle)
		} else {
			s.handleGoogleTransparent(w, r, suffix)
		}
		return
	}
	if countTokensEndpoints[path] {
		s.handleCountTokens(w, r)
		return
	}
	if proto, ok := endpoints[path]; ok {
		s.handleProxy(w, r, proto)
		return
	}
	s.writeErr(w, 404, "not found", "proxy_error")
}

// handleSetKey 处理面板上的启用/停用。
func (s *Server) handleSetKey(w http.ResponseWriter, r *http.Request) {
	// Content-Type / Origin 的跨站防护已由 handlePost 的 requireJSONPost 统一
	// 处理（这是一个改状态的口子，不能接受 text/plain 之类的简单请求）。
	_, body, ok := readJSONBodyChecked(w, r)
	if !ok {
		return
	}
	if s.keys == nil {
		s.writeErr(w, 400, "no key pool configured", "invalid_request_error")
		return
	}
	kid, _ := body["kid"].(string)
	action, _ := body["action"].(string)
	entry, err := s.keys.SetState(kid, action)
	if err != nil || entry == nil {
		s.writeErr(w, 404, fmt.Sprintf("unknown key or action: %q / %q", kid, action),
			"proxy_error")
		return
	}
	s.writeJSON(w, 200, map[string]any{"ok": true,
		"key": map[string]any{"kid": entry.Kid, "state": entry.State}})
}
