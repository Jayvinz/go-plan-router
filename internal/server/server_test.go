package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jayvinz/simple-llm-router/internal/cachediag"
	"github.com/Jayvinz/simple-llm-router/internal/config"
	"github.com/Jayvinz/simple-llm-router/internal/instance"
	"github.com/Jayvinz/simple-llm-router/internal/keypool"
	"github.com/Jayvinz/simple-llm-router/internal/logx"
	"github.com/Jayvinz/simple-llm-router/internal/mockupstream"
	"github.com/Jayvinz/simple-llm-router/internal/session"
	"github.com/Jayvinz/simple-llm-router/internal/store"
	"github.com/Jayvinz/simple-llm-router/internal/upstream"
)

type harness struct {
	t       *testing.T
	proxy   *httptest.Server
	mock    *mockupstream.Server
	mockURL string
	store   *store.Store
	keys    *keypool.Pool
	opts    *config.Options
	srv     *Server
	client  *upstream.Client
}

// setup 起一套"假上游 + 代理"，每个用例一套独立的状态（库、key 池、熔断器），
// 互不影响。
func setup(t *testing.T, mcfg mockupstream.Config, args ...string) *harness {
	t.Helper()
	mock := mockupstream.New(mcfg)
	mockSrv := httptest.NewServer(mock.Handler())
	t.Cleanup(mockSrv.Close)
	h := setupWithBase(t, mockSrv.URL+"/v1", args...)
	h.mock = mock
	h.mockURL = mockSrv.URL
	return h
}

// setupWithBase 同 setup，但上游换成调用方给的自定义 base URL（用来测需要
// 观察连接来源、mockupstream 覆盖不到的场景）。
func setupWithBase(t *testing.T, baseURL string, args ...string) *harness {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("UPSTREAM_BASE_URL", baseURL)
	t.Setenv("UPSTREAM_PROVIDER", "generic")
	t.Setenv("UPSTREAM_API_KEYS", "main=oc_sk_main_1111, backup=oc_sk_backup_2222")
	t.Setenv("PROXY_ACCESS_KEYS", "")
	t.Setenv("PORT", "")

	base := []string{"--dir", dir, "--db", filepath.Join(dir, "metrics.db"),
		"--no-sync", "--timeout-idle", "2", "--timeout-ttft", "3",
		"--breaker-threshold", "0"}
	opts, err := config.Parse(append(base, args...))
	if err != nil {
		t.Fatalf("config.Parse: %v", err)
	}

	st, err := store.Open(opts.DBPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(st.Close)

	keys, _ := keypool.Build(opts.KeysRaw, opts.SingleKey, opts.KeyMode)
	client := upstream.New(upstream.Config{
		Proxy: opts.Proxy, ConnectTimeout: opts.TimeoutConnect,
		TTFTimeout: opts.TimeoutTTFT, IdleTimeout: opts.TimeoutIdle,
		PoolIdle: opts.PoolIdle, MaxIdlePerHost: opts.PoolMaxIdle,
		KeepAlive: opts.TCPKeepAlive, BreakerThreshold: opts.BreakerThreshold,
		BreakerOpen: opts.BreakerOpen, RetryConn: opts.ConnRetries,
		HTTP2:               opts.HTTP2,
		HTTP2Ping:           opts.HTTP2Ping,
		HTTP2PingTimeout:    opts.HTTP2PingTimeout,
		HTTP2WriteTimeout:   opts.HTTP2WriteTimeout,
		HTTP2LargeBodyBytes: opts.HTTP2LargeBytes,
		HTTP3:               opts.HTTP3,
	})
	t.Cleanup(client.Close)

	reg := session.NewRegistry(session.Mode(opts.SessionMode), 64, true, st)
	diag := cachediag.New()
	diag.AttachPrevLookup(st.PrevOfSID)

	srv := New(Deps{
		Opts: opts, Store: st, Keys: keys, Reg: reg, Diag: diag, Client: client,
		Log: logx.Discard(),
		Catalog: NewCatalog(st, keys, client, opts.Endpoints.Models,
			opts.TimeoutTTFT, opts.ClientHeaders),
		Inst: instance.New("test", opts.Host, opts.Port, opts.Dir, opts.DBPath, config.Version),
	})
	proxy := httptest.NewServer(srv)
	t.Cleanup(proxy.Close)

	return &harness{t: t, proxy: proxy, store: st, keys: keys, opts: opts,
		srv: srv, client: client}
}

func (h *harness) url(path string) string { return h.proxy.URL + path }

func (h *harness) post(path string, body any, header map[string]string) *http.Response {
	h.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		h.t.Fatal(err)
	}
	req, err := http.NewRequest("POST", h.url(path), bytes.NewReader(raw))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("POST %s: %v", path, err)
	}
	return resp
}

func readAll(t *testing.T, r io.Reader) []byte {
	t.Helper()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("读响应体: %v", err)
	}
	return b
}

func (h *harness) rows() []map[string]any {
	return h.store.Requests(50, "", "", "", 0, 0)
}

func TestChatNonStreamPassthrough(t *testing.T) {
	h := setup(t, mockupstream.Config{CachedTokens: 600, PromptTokens: 1000})
	resp := h.post("/v1/chat/completions", map[string]any{
		"model":    "deepseek-v4.1-flash",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, nil)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		t.Fatalf("状态码 = %d, body=%s", resp.StatusCode, readAll(t, resp.Body))
	}
	body := readAll(t, resp.Body)
	if !strings.Contains(string(body), "hello from mock") {
		t.Fatalf("上游响应应原样转发: %s", body)
	}

	calls := h.mock.Calls()
	if len(calls) != 1 {
		t.Fatalf("上游收到 %d 次请求", len(calls))
	}
	// 上游 key 只能来自服务端池，客户端永远不自带
	if calls[0].Auth != "Bearer oc_sk_main_1111" {
		t.Fatalf("上游收到的 Authorization = %q", calls[0].Auth)
	}
	// generic 上游默认不发会话头（严格校验未知头的上游会 400）
	if calls[0].Session != "" {
		t.Fatalf("generic 上游不该收到 x-opencode-session: %q", calls[0].Session)
	}

	rows := h.rows()
	if len(rows) != 1 {
		t.Fatalf("应记 1 行, 得到 %d", len(rows))
	}
	r := rows[0]
	if r["status"] != int64(200) || r["protocol"] != "chat" {
		t.Fatalf("记账错误: %+v", r)
	}
	if r["prompt_tokens"] != int64(1000) {
		t.Fatalf("输入 token = %v", r["prompt_tokens"])
	}
	// 非流式没有逐字输出，TTFT 记为总耗时
	if r["ttft_ms"] == nil {
		t.Fatal("非流式也要记 TTFT（取总耗时）")
	}
	if r["first_turn"] != int64(1) {
		t.Fatal("该会话的第一条请求应标记首轮")
	}
}

func TestStreamingForwardsAllChunksAndScansUsage(t *testing.T) {
	h := setup(t, mockupstream.Config{CachedTokens: 300, OutputTokens: 5,
		PromptTokens: 1200})
	resp := h.post("/v1/chat/completions", map[string]any{
		"model":    "m",
		"stream":   true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, nil)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		t.Fatalf("状态码 = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "event-stream") {
		t.Fatalf("Content-Type = %q", ct)
	}
	body := readAll(t, resp.Body)
	text := string(body)
	for _, want := range []string{"hello", " mock", `"usage"`, "[DONE]"} {
		if !strings.Contains(text, want) {
			t.Fatalf("流里缺少 %q:\n%s", want, text)
		}
	}
	// 代理必须自己补 stream_options.include_usage，否则上游不吐 usage
	calls := h.mock.Calls()
	so, _ := calls[0].Body["stream_options"].(map[string]any)
	if so == nil || so["include_usage"] != true {
		t.Fatalf("没注入 stream_options.include_usage: %+v", calls[0].Body["stream_options"])
	}

	rows := h.rows()
	if len(rows) != 1 {
		t.Fatalf("应记 1 行")
	}
	r := rows[0]
	if r["stream"] != int64(1) {
		t.Fatal("应记为流式")
	}
	if r["output_tokens"] != int64(5) {
		t.Fatalf("输出 token = %v (尾部 usage 没扫到?)", r["output_tokens"])
	}
	if r["cached_tokens"] != int64(300) {
		t.Fatalf("缓存命中 = %v", r["cached_tokens"])
	}
	if r["ttft_ms"] == nil {
		t.Fatal("流式应记录首字延迟")
	}
}

func TestResponsesAndMessagesProtocols(t *testing.T) {
	h := setup(t, mockupstream.Config{CachedTokens: 200, PromptTokens: 1000})
	resp := h.post("/v1/responses", map[string]any{
		"model": "subq-savant-1.4-free", "input": "say hi",
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("responses 状态码 = %d, %s", resp.StatusCode, readAll(t, resp.Body))
	}
	_ = resp.Body.Close()

	resp = h.post("/v1/messages", map[string]any{
		"model": "claude-haiku-5-5", "max_tokens": 32,
		"messages": []any{map[string]any{"role": "user", "content": "say ok"}},
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("messages 状态码 = %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	calls := h.mock.Calls()
	if len(calls) != 2 {
		t.Fatalf("上游调用次数 = %d", len(calls))
	}
	if !strings.HasSuffix(calls[0].Path, "/v1/responses") {
		t.Fatalf("responses 落点 = %q", calls[0].Path)
	}
	if !strings.HasSuffix(calls[1].Path, "/v1/messages") {
		t.Fatalf("messages 落点 = %q", calls[1].Path)
	}

	rows := h.rows()
	protos := map[string]bool{}
	for _, r := range rows {
		protos[r["protocol"].(string)] = true
	}
	if !protos["responses"] || !protos["messages"] {
		t.Fatalf("协议没记全: %+v", protos)
	}
	// Anthropic 口径: 总输入 = input + cache_read + cache_creation。
	// 假上游回的 input_tokens=1000、cache_read=200，所以总量必须是 1200；
	// 直接拿 input_tokens 当输入会算出 20% 的假命中率。
	for _, r := range rows {
		if r["protocol"] == "messages" {
			if r["prompt_tokens"] != int64(1200) {
				t.Fatalf("messages 的总输入 = %v, want 1200", r["prompt_tokens"])
			}
			if r["cached_tokens"] != int64(200) {
				t.Fatalf("messages 的命中 = %v, want 200", r["cached_tokens"])
			}
		}
	}
}

// TestCountTokensRejectsMalformedSessionOverride 守住：请求体里的
// session_id / session 覆盖值要走与会话头相同的校验。含换行的值若直接进
// 上游请求头，Go 的 HTTP 客户端会拒发导致 502 并误伤熔断器。
func TestCountTokensRejectsMalformedSessionOverride(t *testing.T) {
	h := setup(t, mockupstream.Config{}, "--session-header")
	resp := h.post("/v1/messages/count_tokens", map[string]any{
		"model":      "claude-haiku-5-5",
		"messages":   []any{map[string]any{"role": "user", "content": "x"}},
		"session_id": "bad\nvalue",
	}, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("畸形 session_id 应被忽略而不是让请求失败, 得到 %d", resp.StatusCode)
	}
	// 超长值同样忽略
	resp = h.post("/v1/messages/count_tokens", map[string]any{
		"model":    "claude-haiku-5-5",
		"messages": []any{map[string]any{"role": "user", "content": "x"}},
		"session":  strings.Repeat("a", 300),
	}, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("超长 session 覆盖值应被忽略, 得到 %d", resp.StatusCode)
	}
	for _, c := range h.mock.Calls() {
		if strings.Contains(c.Session, "\n") || len(c.Session) > 256 {
			t.Fatalf("非法会话值不该出现在上游请求头: %q", c.Session)
		}
	}
}

// TestTransparentForwardRetriesKeyFault 守住 count_tokens 这类透明转发也会
// 把 401/429 回报给 key 池并换下一个 key 重试（以前坏 key 会一直留在池里）。
func TestTransparentForwardRetriesKeyFault(t *testing.T) {
	h := setup(t, mockupstream.Config{
		FailKeys: map[string]*mockupstream.KeyFail{
			"Bearer oc_sk_main_1111": {Status: 401, Times: 1, Body: `{"error":{"message":"invalid api key"}}`},
		},
	})
	resp := h.post("/v1/messages/count_tokens", map[string]any{
		"model":    "claude-haiku-5-5",
		"messages": []any{map[string]any{"role": "user", "content": "x"}},
	}, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("主 key 失效后应自动换 backup 重试成功, 得到 %d", resp.StatusCode)
	}
	calls := h.mock.Calls()
	if len(calls) != 2 {
		t.Fatalf("应尝试两个 key, 实际调用 %d 次", len(calls))
	}
	if calls[1].Auth != "Bearer oc_sk_backup_2222" {
		t.Fatalf("第二次应使用 backup key, 实际 %q", calls[1].Auth)
	}
	main := h.keys.ByKid(keypool.Kid("oc_sk_main_1111"))
	if main == nil || main.State == keypool.StateActive {
		t.Fatalf("401 后主 key 应被标记不可用: %+v", main)
	}
}

// TestUpstreamResponseHeadersWhitelisted 守住 Retry-After / ratelimit 与
// request-id 能透传到下游，其余上游头不转。
func TestUpstreamResponseHeadersWhitelisted(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "7")
		w.Header().Set("request-id", "req_123")
		w.Header().Set("x-ratelimit-remaining", "9")
		w.Header().Set("Set-Cookie", "a=b")
		w.WriteHeader(429)
		_, _ = io.WriteString(w, `{"error":{"message":"rate limited"}}`)
	}))
	t.Cleanup(up.Close)
	h := setupWithBase(t, up.URL+"/v1", "--breaker-threshold", "0")
	resp := h.post("/v1/chat/completions", map[string]any{
		"model":    "m",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != 429 {
		t.Fatalf("状态码 = %d, want 429", resp.StatusCode)
	}
	if got := resp.Header.Get("Retry-After"); got != "7" {
		t.Fatalf("Retry-After 应透传, 得到 %q", got)
	}
	if got := resp.Header.Get("request-id"); got != "req_123" {
		t.Fatalf("request-id 应透传, 得到 %q", got)
	}
	if got := resp.Header.Get("x-ratelimit-remaining"); got != "9" {
		t.Fatalf("x-ratelimit-remaining 应透传, 得到 %q", got)
	}
	if got := resp.Header.Get("Set-Cookie"); got != "" {
		t.Fatalf("非白名单响应头不该透传: %q", got)
	}
}

func TestCountTokensIsForwardedButNotRecorded(t *testing.T) {
	h := setup(t, mockupstream.Config{})
	resp := h.post("/v1/messages/count_tokens", map[string]any{
		"model":      "claude-haiku-5-5",
		"messages":   []any{map[string]any{"role": "user", "content": "x"}},
		"session_id": "should-be-stripped",
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("状态码 = %d", resp.StatusCode)
	}
	body := readAll(t, resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(body), "input_tokens") {
		t.Fatalf("应透明转发上游响应: %s", body)
	}
	if len(h.rows()) != 0 {
		t.Fatalf("count_tokens 不该进指标库（否则面板全是 prompt=0 的行）: %d 行", len(h.rows()))
	}
	if calls := h.mock.Calls(); len(calls) != 1 || calls[0].Body["session_id"] != nil {
		t.Fatalf("session_id 应该被摘掉再转发: %+v", calls[0].Body)
	}
}

func TestSessionHeaderSentForOpenCodeProvider(t *testing.T) {
	h := setup(t, mockupstream.Config{RequireKey: "oc_sk_main_1111"},
		"--upstream-provider", "opencode")
	resp := h.post("/v1/chat/completions", map[string]any{
		"model":    "m",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, map[string]string{"X-Conversation-ID": "conv-1"})
	if resp.StatusCode != 200 {
		t.Fatalf("状态码 = %d, %s", resp.StatusCode, readAll(t, resp.Body))
	}
	_ = resp.Body.Close()
	calls := h.mock.Calls()
	if calls[0].Session == "" {
		t.Fatal("opencode 上游必须收到 x-opencode-session（它决定缓存命名空间）")
	}
	if !strings.HasPrefix(calls[0].Session, "ses_") {
		t.Fatalf("会话头 = %q", calls[0].Session)
	}
	// 同一个 X-Conversation-ID 两轮必须得到同一个会话头
	resp = h.post("/v1/chat/completions", map[string]any{
		"model": "m",
		"messages": []any{
			map[string]any{"role": "user", "content": "hi"},
			map[string]any{"role": "assistant", "content": "hello"},
			map[string]any{"role": "user", "content": "again"},
		},
	}, map[string]string{"X-Conversation-ID": "conv-1"})
	_ = resp.Body.Close()
	calls = h.mock.Calls()
	if calls[0].Session != calls[1].Session {
		t.Fatalf("同一会话的 sid 漂移了: %q -> %q", calls[0].Session, calls[1].Session)
	}
}

func TestCommandCodeSessionHeaderSentForCommandCodeProvider(t *testing.T) {
	h := setup(t, mockupstream.Config{RequireKey: "oc_sk_main_1111"},
		"--upstream-provider", "commandcode")
	resp := h.post("/v1/chat/completions", map[string]any{
		"model":    "m",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, map[string]string{"X-Conversation-ID": "conv-1"})
	if resp.StatusCode != 200 {
		t.Fatalf("状态码 = %d, %s", resp.StatusCode, readAll(t, resp.Body))
	}
	_ = resp.Body.Close()
	calls := h.mock.Calls()
	if calls[0].CommandCodeSession == "" {
		t.Fatal("commandcode 上游必须收到 CommandCode-Session-Id（缺失会 400 session_id_required）")
	}
	if !strings.HasPrefix(calls[0].CommandCodeSession, "ses_") {
		t.Fatalf("会话头 = %q", calls[0].CommandCodeSession)
	}
	if calls[0].Session != "" {
		t.Fatalf("commandcode 上游不该收到 x-opencode-session: %q", calls[0].Session)
	}
	// 同一个 X-Conversation-ID 两轮必须得到同一个会话头
	resp = h.post("/v1/chat/completions", map[string]any{
		"model": "m",
		"messages": []any{
			map[string]any{"role": "user", "content": "hi"},
			map[string]any{"role": "assistant", "content": "hello"},
			map[string]any{"role": "user", "content": "again"},
		},
	}, map[string]string{"X-Conversation-ID": "conv-1"})
	_ = resp.Body.Close()
	calls = h.mock.Calls()
	if calls[0].CommandCodeSession != calls[1].CommandCodeSession {
		t.Fatalf("同一会话的 session id 漂移了: %q -> %q",
			calls[0].CommandCodeSession, calls[1].CommandCodeSession)
	}
}

func TestCommandCodeSessionUsesClientSessionHeader(t *testing.T) {
	// 原生 OpenCode 不带 X-Conversation-ID，但会带 x-session-id（affinity）。
	// 即使消息历史被改写（指纹会变），同一个客户端会话头也必须算出同一个
	// CommandCode-Session-Id。
	h := setup(t, mockupstream.Config{}, "--upstream-provider", "commandcode")
	hdr := map[string]string{"x-session-id": "client-session-affinity-1"}
	resp := h.post("/v1/chat/completions", map[string]any{
		"model":    "m",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, hdr)
	_ = resp.Body.Close()
	resp = h.post("/v1/chat/completions", map[string]any{
		"model":    "m",
		"messages": []any{map[string]any{"role": "user", "content": "hi, edited history"}},
	}, hdr)
	_ = resp.Body.Close()
	calls := h.mock.Calls()
	if len(calls) != 2 {
		t.Fatalf("上游收到 %d 次请求", len(calls))
	}
	if calls[0].CommandCodeSession == "" {
		t.Fatal("必须发送 CommandCode-Session-Id")
	}
	if calls[0].CommandCodeSession != calls[1].CommandCodeSession {
		t.Fatalf("同一客户端会话头应产生同一个值: %q -> %q",
			calls[0].CommandCodeSession, calls[1].CommandCodeSession)
	}
	// 不同客户端会话头必须得到不同值
	resp = h.post("/v1/chat/completions", map[string]any{
		"model":    "m",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, map[string]string{"x-session-id": "client-session-affinity-2"})
	_ = resp.Body.Close()
	calls = h.mock.Calls()
	if calls[2].CommandCodeSession == calls[0].CommandCodeSession {
		t.Fatal("不同客户端会话头不应算出同一个 CommandCode-Session-Id")
	}
}

// TestLargeRequestsBypassHTTP2OnAllPaths 守住“请求体达到阈值才走独立 h1”
// 在三条路径上都生效：handleProxy（chat）、Anthropic count_tokens 与 Google
// countTokens（forwardTransparent）。带图片的请求不再无条件分流：小于阈值
// 的带图请求仍留在主池，达到阈值的（无论是否含图）才落到另一条连接上。
func TestLargeRequestsBypassHTTP2OnAllPaths(t *testing.T) {
	var mu sync.Mutex
	var ports []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, port, _ := net.SplitHostPort(r.RemoteAddr)
		mu.Lock()
		ports = append(ports, port)
		mu.Unlock()
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"1","object":"chat.completion","model":"m",`+
			`"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],`+
			`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	t.Cleanup(up.Close)
	h := setupWithBase(t, up.URL+"/v1", "--http2", "--http2-large-mb", "0.01")

	lastPort := func() string {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if len(ports) == 0 {
			t.Fatal("上游没有收到请求")
		}
		return ports[len(ports)-1]
	}
	post := func(path string, body any) string {
		t.Helper()
		resp := h.post(path, body, nil)
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != 200 {
			t.Fatalf("%s 状态码 = %d, %s", path, resp.StatusCode, readAll(t, resp.Body))
		}
		return lastPort()
	}
	textChat := map[string]any{
		"model":    "m",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}
	imageChat := func(data string) map[string]any {
		return map[string]any{
			"model": "m",
			"messages": []any{map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64," + data}},
				map[string]any{"type": "text", "text": "看图"},
			}}},
		}
	}
	big := strings.Repeat("A", 20000)

	main := post("/v1/chat/completions", textChat)
	if again := post("/v1/chat/completions", textChat); again != main {
		t.Fatalf("小文本请求应复用主连接池: %s -> %s", main, again)
	}
	// 小图低于阈值，也留在主池（图片不再无条件分流）
	if got := post("/v1/chat/completions", imageChat("AAAA")); got != main {
		t.Fatalf("小图 chat 请求应留在主连接池: %s != %s", got, main)
	}
	h1 := post("/v1/chat/completions", imageChat(big))
	if h1 == main {
		t.Fatal("超阈值的大 chat 请求应走独立 HTTP/1.1 连接池")
	}
	if again := post("/v1/chat/completions", imageChat(big)); again != h1 {
		t.Fatalf("大请求应复用 h1 连接池: %s -> %s", h1, again)
	}
	// Anthropic count_tokens（forwardTransparent 路径）
	if got := post("/v1/messages/count_tokens", map[string]any{
		"model": "m",
		"messages": []any{map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "image", "source": map[string]any{
				"type": "base64", "media_type": "image/png", "data": big}},
			map[string]any{"type": "text", "text": "看图"},
		}}},
	}); got != h1 {
		t.Fatalf("超阈值 count_tokens 应走独立 h1 连接池: %s != %s", got, h1)
	}
	// Google countTokens（forwardTransparent 路径）
	if got := post("/v1beta/models/gemini-x:countTokens", map[string]any{
		"contents": []any{map[string]any{"role": "user", "parts": []any{
			map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": big}},
		}}},
	}); got != h1 {
		t.Fatalf("超阈值 Google countTokens 应走独立 h1 连接池: %s != %s", got, h1)
	}
}

func TestAccessKeyGate(t *testing.T) {
	h := setup(t, mockupstream.Config{}, "--access-key", "s3cret")
	// 没带口令
	resp := h.post("/v1/chat/completions", map[string]any{"model": "m", "messages": []any{}},
		nil)
	if resp.StatusCode != 401 {
		t.Fatalf("无口令应 401, 得到 %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// 带对口令
	resp = h.post("/v1/chat/completions", map[string]any{
		"model":    "m",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, map[string]string{"Authorization": "Bearer s3cret"})
	if resp.StatusCode != 200 {
		t.Fatalf("带口令应 200, 得到 %d", resp.StatusCode)
	}
	_ = resp.Body.Close()
	// 客户端带来的口令绝不能出现在上游请求里：上游 key 只来自服务端池
	if calls := h.mock.Calls(); calls[0].Auth != "Bearer oc_sk_main_1111" {
		t.Fatalf("上游收到了客户端口令? %q", calls[0].Auth)
	}
	// 指标里存的是口令哈希，不是明文
	rows := h.rows()
	if len(rows) != 1 || !strings.HasPrefix(rows[0]["caller"].(string), "caller_") {
		t.Fatalf("caller 应为哈希短码: %v", rows[0]["caller"])
	}

	// 页面与健康检查不受保护（否则浏览器没机会弹口令框）
	for _, path := range []string{"/", "/health"} {
		resp, err := http.Get(h.url(path))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s 不该要口令, 得到 %d", path, resp.StatusCode)
		}
	}
	// /api 受保护
	resp, err := http.Get(h.url("/api/summary?hours=1"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("/api 应受保护, 得到 %d", resp.StatusCode)
	}
}

func TestKeyRetryOnQuotaExhausted(t *testing.T) {
	h := setup(t, mockupstream.Config{
		FailKeys: map[string]*mockupstream.KeyFail{
			"Bearer oc_sk_main_1111": {Status: 429, Times: 1},
		},
	})
	resp := h.post("/v1/chat/completions", map[string]any{
		"model":    "m",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("换 key 后应成功, 得到 %d: %s", resp.StatusCode, readAll(t, resp.Body))
	}
	_ = resp.Body.Close()

	calls := h.mock.Calls()
	if len(calls) != 2 {
		t.Fatalf("应重试一次, 上游收到 %d 次", len(calls))
	}
	if calls[1].Auth != "Bearer oc_sk_backup_2222" {
		t.Fatalf("重试应换第二个 key, 实际 %q", calls[1].Auth)
	}
	// 第一个 key 被标记为额度耗尽
	first := h.keys.ByKid(keypool.Kid("oc_sk_main_1111"))
	if first.State != keypool.StateExhausted {
		t.Fatalf("429 带额度字样应判额度耗尽, 实际 %q", first.State)
	}
	// 记账归属应改成真正服务的那个 key
	rows := h.rows()
	if rows[0]["key_id"] != keypool.Kid("oc_sk_backup_2222") {
		t.Fatalf("key 归属 = %v, 应为 backup", rows[0]["key_id"])
	}
	if rows[0]["status"] != int64(200) {
		t.Fatalf("最终状态应记 200, 得到 %v", rows[0]["status"])
	}
}

func TestUpstream4xxPassthrough(t *testing.T) {
	h := setup(t, mockupstream.Config{Status: 400,
		StatusBody: `{"error":{"type":"validation_error","message":"input/6/output: must be string"}}`})
	resp := h.post("/v1/responses", map[string]any{"model": "m", "input": "x"}, nil)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 400 {
		t.Fatalf("状态码 = %d", resp.StatusCode)
	}
	body := readAll(t, resp.Body)
	// 上游错误体要原样回给客户端 —— 用户需要看到上游的原文才能改请求
	if !strings.Contains(string(body), "input/6/output") {
		t.Fatalf("错误体没原样透传: %s", body)
	}
	rows := h.rows()
	if rows[0]["status"] != int64(400) {
		t.Fatalf("应记 400, 得到 %v", rows[0]["status"])
	}
	if !strings.Contains(rows[0]["error"].(string), "input/6/output") {
		t.Fatalf("错误信息应落库: %v", rows[0]["error"])
	}
	// 4xx 是请求问题，不该把 key 判死
	if e := h.keys.ByKid(keypool.Kid("oc_sk_main_1111")); e.State != keypool.StateActive {
		t.Fatalf("400 不该动 key 状态: %q", e.State)
	}
}

func TestCircuitBreakerFastFails(t *testing.T) {
	h := setup(t, mockupstream.Config{Status: 503}, "--breaker-threshold", "2",
		"--breaker-open", "30")
	body := map[string]any{"model": "m",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	for i := 0; i < 2; i++ {
		resp := h.post("/v1/chat/completions", body, nil)
		_ = resp.Body.Close()
		if resp.StatusCode != 503 {
			t.Fatalf("第 %d 次状态码 = %d", i+1, resp.StatusCode)
		}
	}
	before := len(h.mock.Calls())
	resp := h.post("/v1/chat/completions", body, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != 503 {
		t.Fatalf("熔断期间应 503, 得到 %d", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("熔断响应必须带 Retry-After，让守规矩的客户端自己退避")
	}
	if after := len(h.mock.Calls()); after != before {
		t.Fatalf("熔断期间不该再打上游: %d -> %d", before, after)
	}
	// 面板上能看到熔断状态
	stats := h.client.Stats(h.opts.Endpoints.Chat)
	breaker := stats["breaker"].(map[string]any)
	if breaker["state"] != "open" {
		t.Fatalf("熔断器状态 = %v", breaker["state"])
	}
}

func TestIdleTimeoutEndsStream(t *testing.T) {
	// 每块间隔 900ms，流内 idle 预算 300ms —— 上游一个字都没吐就该判死，
	// 而不是让下游干等。
	h := setup(t, mockupstream.Config{ChunkDelay: 900 * time.Millisecond},
		"--timeout-idle", "0.3", "--breaker-threshold", "5")
	resp := h.post("/v1/chat/completions", map[string]any{
		"model":    "m",
		"stream":   true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, nil)
	start := time.Now()
	// 客户端会先收到一部分，然后流被代理掐断；必须及时收到结束与 error 帧，
	// 不能挂到客户端自己的超时。
	raw, err := io.ReadAll(resp.Body)
	elapsed := time.Since(start)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("读流失败: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("idle 超时后流应在 2 秒内结束, 实际用了 %v", elapsed)
	}
	if !strings.Contains(string(raw), "upstream stream idle timeout") {
		t.Fatalf("流内应补一条 SSE error 帧告知原因, 实际: %s", raw)
	}

	// idle 超时可能发生在第一个 chunk 之前也可能之后，两种都记 504
	deadline := time.Now().Add(2 * time.Second)
	for {
		rows := h.rows()
		if len(rows) == 1 && rows[0]["status"] != nil {
			if rows[0]["status"] != int64(504) {
				t.Fatalf("状态应记 504, 得到 %v (%v)", rows[0]["status"], rows[0]["error"])
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("等待 504 落库超时")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// 响应头早就 200 了，但流内超时必须给熔断器记失败（否则阈值 >1 永远打不开）
	br := h.client.Stats(h.opts.Endpoints.Chat)["breaker"].(map[string]any)
	if got, _ := br["fails"].(int); got < 1 {
		t.Fatalf("流内 idle 超时应计入熔断失败, 实际: %+v", br)
	}
}

func TestClientCancelWhileWaitingHeadersRecords499WithoutBreaker(t *testing.T) {
	// 上游先"想" 600ms 才回头；下游在等待期间取消。以前这种取消会被记成
	// 502 context canceled，还会给熔断器记一次失败（阈值 1 就直接熔断）。
	h := setup(t, mockupstream.Config{TTFTDelay: 600 * time.Millisecond},
		"--breaker-threshold", "1", "--breaker-open", "30")
	ctx, cancel := context.WithCancel(context.Background())
	raw := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
	req, err := http.NewRequestWithContext(ctx, "POST", h.url("/v1/chat/completions"),
		strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	done := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		done <- err
	}()
	// 等上游确实收到请求（代理正卡在等响应头），再取消下游。
	wait := time.Now().Add(2 * time.Second)
	for len(h.mock.Calls()) == 0 {
		if time.Now().After(wait) {
			t.Fatal("等待上游收到请求超时")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done

	deadline := time.Now().Add(2 * time.Second)
	for {
		rows := h.rows()
		if len(rows) == 1 && rows[0]["status"] != nil {
			if rows[0]["status"] != int64(499) {
				t.Fatalf("下游取消应记 499, 得到 %v (%v)", rows[0]["status"], rows[0]["error"])
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("等待 499 落库超时")
		}
		time.Sleep(20 * time.Millisecond)
	}
	stats := h.client.Stats(h.opts.Endpoints.Chat)
	br := stats["breaker"].(map[string]any)
	if br["state"] != "closed" || br["fails"] != 0 {
		t.Fatalf("下游取消不该计入熔断: %+v", br)
	}
	if stats["failures"].(int64) != 0 {
		t.Fatalf("下游取消不该计入池失败数: %v", stats["failures"])
	}
	if n := len(h.mock.Calls()); n != 1 {
		t.Fatalf("取消后不该重试上游, 上游收到 %d 次", n)
	}
}

func TestCountTokensCancelDoesNotTripBreaker(t *testing.T) {
	h := setup(t, mockupstream.Config{TTFTDelay: 600 * time.Millisecond},
		"--breaker-threshold", "1", "--breaker-open", "30")
	ctx, cancel := context.WithCancel(context.Background())
	raw := `{"model":"claude-haiku-5-5","messages":[{"role":"user","content":"hi"}]}`
	req, err := http.NewRequestWithContext(ctx, "POST", h.url("/v1/messages/count_tokens"),
		strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	done := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		done <- err
	}()
	wait := time.Now().Add(2 * time.Second)
	for len(h.mock.Calls()) == 0 {
		if time.Now().After(wait) {
			t.Fatal("等待上游收到 count_tokens 请求超时")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done

	// 给代理侧一点时间处理这次取消（旧代码会在这时给熔断器记失败并直接打开）。
	time.Sleep(150 * time.Millisecond)
	br := h.client.Stats(h.opts.Endpoints.Messages)["breaker"].(map[string]any)
	if br["state"] == "open" || br["fails"] != 0 {
		t.Fatalf("count_tokens 的下游取消不该影响熔断: %+v", br)
	}
}

func TestClientDisconnectRecords499(t *testing.T) {
	h := setup(t, mockupstream.Config{ChunkDelay: 60 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	raw := `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	req, err := http.NewRequestWithContext(ctx, "POST", h.url("/v1/chat/completions"),
		strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	// 读到第一块就断开
	buf := make([]byte, 16)
	_, _ = resp.Body.Read(buf)
	cancel()
	_ = resp.Body.Close()

	deadline := time.Now().Add(2 * time.Second)
	for {
		rows := h.rows()
		if len(rows) == 1 && rows[0]["status"] != nil {
			if rows[0]["status"] != int64(499) {
				t.Fatalf("客户端断开应记 499（不能算成功，否则污染成功率与费用）: %v %v",
					rows[0]["status"], rows[0]["error"])
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("等待 499 落库超时")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestModelsEndpointReportsKeyFault 守住 /v1/models 也会把 401/429 回报给
// key 池：坏 key 被标记后，下一次目录请求自动换下一个可用 key。
func TestModelsEndpointReportsKeyFault(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		mu.Lock()
		seen = append(seen, auth)
		mu.Unlock()
		if auth == "Bearer oc_sk_main_1111" {
			w.WriteHeader(401)
			_, _ = io.WriteString(w, `{"error":{"message":"invalid api key"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"after-backup","name":"after-backup"}]}`)
	}))
	t.Cleanup(up.Close)
	h := setupWithBase(t, up.URL+"/v1", "--breaker-threshold", "0")

	resp, err := http.Get(h.url("/v1/models"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("上游 401 时应回本地缓存 200, 得到 %d", resp.StatusCode)
	}
	main := h.keys.ByKid(keypool.Kid("oc_sk_main_1111"))
	if main == nil || main.State == keypool.StateActive {
		t.Fatalf("401 后主 key 应被标记不可用: %+v", main)
	}

	resp, err = http.Get(h.url("/v1/models"))
	if err != nil {
		t.Fatal(err)
	}
	body := readAll(t, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "after-backup") {
		t.Fatalf("第二次请求应使用 backup key 拉回目录: %d %s", resp.StatusCode, body)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[1] != "Bearer oc_sk_backup_2222" {
		t.Fatalf("第二次应换 backup key: %v", seen)
	}
}

func TestModelsEndpointFallsBackToCache(t *testing.T) {
	h := setup(t, mockupstream.Config{}, "--breaker-threshold", "1")
	// 先成功同步一次，把目录写进库
	resp, err := http.Get(h.url("/v1/models"))
	if err != nil {
		t.Fatal(err)
	}
	body := readAll(t, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "deepseek-v4.1-flash") {
		t.Fatalf("首次拉目录失败: %d %s", resp.StatusCode, body)
	}
	if len(h.store.Models()) == 0 {
		t.Fatal("目录应已落库")
	}

	// 上游挂了之后仍然要能列出模型（列模型不花钱，没必要连列表都拿不到）
	h.mock.SetStatus(503)
	resp, err = http.Get(h.url("/v1/models"))
	if err != nil {
		t.Fatal(err)
	}
	body = readAll(t, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("上游不可用时应回本地缓存, 得到 %d", resp.StatusCode)
	}
	if !strings.Contains(string(body), "deepseek-v4.1-flash") {
		t.Fatalf("缓存目录没回: %s", body)
	}
}

func TestKeyPanelToggle(t *testing.T) {
	h := setup(t, mockupstream.Config{})
	kid := keypool.Kid("oc_sk_main_1111")
	payload, _ := json.Marshal(map[string]any{"kid": kid, "action": "disable"})
	req, _ := http.NewRequest("POST", h.url("/api/keys"), bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("停用 key 状态码 = %d", resp.StatusCode)
	}
	if e := h.keys.ByKid(kid); e.State != keypool.StateDisabled {
		t.Fatalf("key 没被停用: %q", e.State)
	}
	// 非 JSON 的 Content-Type 必须被挡住：那是伪造简单请求绕 CORS 的唯一途径
	req, _ = http.NewRequest("POST", h.url("/api/keys"),
		bytes.NewReader([]byte(`{"kid":"x","action":"disable"}`)))
	req.Header.Set("Content-Type", "text/plain")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 415 {
		t.Fatalf("text/plain 应被 415 挡住, 得到 %d", resp.StatusCode)
	}
}

func TestDashboardAndHealth(t *testing.T) {
	h := setup(t, mockupstream.Config{})
	resp, err := http.Get(h.url("/"))
	if err != nil {
		t.Fatal(err)
	}
	page := readAll(t, resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(page), "转发面板") {
		t.Fatal("面板页没返回")
	}

	resp, err = http.Get(h.url("/health"))
	if err != nil {
		t.Fatal(err)
	}
	var health map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if health["ok"] != true {
		t.Fatal("/health 应回 ok=true")
	}
	if health["app"] != config.AppName {
		t.Fatalf("/health 应带 app 标识: %v", health["app"])
	}
	// 端口探查靠这两个字段认"自己人"
	if _, ok := health["pool"]; !ok {
		t.Fatal("/health 必须带 pool（端口冲突时用来识别是不是本程序的实例）")
	}
	inst, ok := health["instance"].(map[string]any)
	if !ok || inst["dir"] == "" {
		t.Fatalf("/health 必须带实例身份（多实例时用来区分是谁）: %+v", health["instance"])
	}
}

func TestRequestsPaginationHeader(t *testing.T) {
	h := setup(t, mockupstream.Config{})
	for i := 0; i < 5; i++ {
		resp := h.post("/v1/chat/completions", map[string]any{
			"model":    "m",
			"messages": []any{map[string]any{"role": "user", "content": fmt.Sprintf("第 %d 条", i)}},
		}, nil)
		_ = resp.Body.Close()
	}
	resp, err := http.Get(h.url("/api/requests?limit=2&offset=0&hours=24"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if got := resp.Header.Get("X-Total-Count"); got != "5" {
		t.Fatalf("X-Total-Count = %q, want 5（面板分页靠它）", got)
	}
	var rows []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("每页条数 = %d", len(rows))
	}
}

func TestStreamParsingSurvivesSplitChunks(t *testing.T) {
	// 上游把一行 SSE 拆成两个 TCP 包时，首字探测必须仍能认出来（探针按行缓存）。
	h := setup(t, mockupstream.Config{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	raw := `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	req, _ := http.NewRequestWithContext(ctx, "POST", h.url("/v1/chat/completions"),
		strings.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	sc := bufio.NewScanner(resp.Body)
	dataLines := 0
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "data:") {
			dataLines++
		}
	}
	if dataLines < 4 {
		t.Fatalf("SSE 行数 = %d", dataLines)
	}
}

// TestProtocolHeadersForwarded 守住一个曾经真的坏过的点:
// 旧实现只发自己拼的五个头, 客户端的 anthropic-version 被整个丢掉 —— 而
// Messages API 把它列为必填, 严格的上游直接 400, 于是三套协议里 messages
// 一条都走不通。实测 amr-link 就是这个行为。
func TestProtocolHeadersForwarded(t *testing.T) {
	h := setup(t, mockupstream.Config{})
	resp := h.post("/v1/messages", map[string]any{
		"model":    "m",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, map[string]string{
		"anthropic-version": "2023-06-01",
		"anthropic-beta":    "prompt-caching-2024-07-31",
	})
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		t.Fatalf("状态码 = %d, body=%s", resp.StatusCode, readAll(t, resp.Body))
	}
	calls := h.mock.Calls()
	if len(calls) != 1 {
		t.Fatalf("上游收到 %d 次请求", len(calls))
	}
	if calls[0].AnthropicVersion != "2023-06-01" {
		t.Fatalf("anthropic-version 没透传: %q", calls[0].AnthropicVersion)
	}
	if calls[0].AnthropicBeta != "prompt-caching-2024-07-31" {
		t.Fatalf("anthropic-beta 没透传: %q", calls[0].AnthropicBeta)
	}
	// 客户端不能覆盖服务端的 key —— 这是整个代代理的前提。
	if calls[0].Auth != "Bearer oc_sk_main_1111" {
		t.Fatalf("上游拿到的是 %q, 应该始终是池里的 key", calls[0].Auth)
	}
}

// TestAnthropicVersionDefaulted 手写 curl 常常漏掉 anthropic-version。
// 这个头的取值是固定协议常量, 补默认值不改变语义, 只是把必然 400 变成能通。
func TestAnthropicVersionDefaulted(t *testing.T) {
	h := setup(t, mockupstream.Config{})
	for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens"} {
		resp := h.post(path, map[string]any{
			"model":    "m",
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		}, nil)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s 状态码 = %d", path, resp.StatusCode)
		}
	}
	calls := h.mock.Calls()
	if len(calls) != 2 {
		t.Fatalf("上游收到 %d 次请求", len(calls))
	}
	for _, c := range calls {
		if c.AnthropicVersion != anthropicDefaultVersion {
			t.Fatalf("%s 没补默认版本: %q", c.Path, c.AnthropicVersion)
		}
	}
}

// TestAnthropicVersionNotInjectedElsewhere 反向断言: chat / responses 属于
// 别的协议族, 不该凭空多出一个 Anthropic 的头。
func TestAnthropicVersionNotInjectedElsewhere(t *testing.T) {
	h := setup(t, mockupstream.Config{})
	for _, path := range []string{"/v1/chat/completions", "/v1/responses"} {
		resp := h.post(path, map[string]any{
			"model":    "m",
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		}, nil)
		_ = resp.Body.Close()
	}
	for _, c := range h.mock.Calls() {
		if c.AnthropicVersion != "" {
			t.Fatalf("%s 不该带 anthropic-version, 实得 %q", c.Path, c.AnthropicVersion)
		}
	}
}

// TestRequestsStatusFilterValidated 守住"写错 status 值不许静默返回全量"。
// 静默忽略的结果是调用方以为过滤生效了，实际看到的是所有记录。
func TestRequestsStatusFilterValidated(t *testing.T) {
	h := setup(t, mockupstream.Config{})
	for range 2 {
		resp := h.post("/v1/chat/completions", map[string]any{
			"model":    "m",
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		}, nil)
		_ = resp.Body.Close()
	}
	get := func(q string) (*http.Response, []byte) {
		resp, err := http.Get(h.url("/api/requests?limit=50" + q))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		raw, _ := io.ReadAll(resp.Body)
		return resp, raw
	}

	resp, raw := get("&status=ok")
	if resp.StatusCode != 200 {
		t.Fatalf("status=ok 状态码 = %d", resp.StatusCode)
	}
	var okRows []map[string]any
	if err := json.Unmarshal(raw, &okRows); err != nil {
		t.Fatal(err)
	}
	if len(okRows) != 2 {
		t.Fatalf("status=ok 应返回 2 行, 实得 %d", len(okRows))
	}

	resp, raw = get("&status=err")
	if resp.StatusCode != 200 {
		t.Fatalf("status=err 状态码 = %d", resp.StatusCode)
	}
	var errRows []map[string]any
	_ = json.Unmarshal(raw, &errRows)
	if len(errRows) != 0 {
		t.Fatalf("status=err 应返回 0 行, 实得 %d", len(errRows))
	}

	resp, raw = get("&status=200")
	if resp.StatusCode != 400 {
		t.Fatalf("status=200 应被拒为 400, 实得 %d, body=%s", resp.StatusCode, raw)
	}
	if !bytes.Contains(raw, []byte("ok / err")) {
		t.Fatalf("错误信息该说清可选值: %s", raw)
	}
}

// TestErrorResponseReadableWithBody 守住"带请求体打到错路径, 响应必须能读回来"。
//
// 早退路径不读请求体, 连接就带着未读数据关闭。Windows 下那是 RST 而不是 FIN,
// 客户端可能连响应都收不到, 报 ECONNRESET —— 看起来像代理没回话。curl 手测
// 是好的, 换个客户端就随机失败, 属于最难查的那类。
func TestErrorResponseReadableWithBody(t *testing.T) {
	h := setup(t, mockupstream.Config{})
	cases := []struct {
		path string
		body string
		want int
	}{
		{"/v1/nope", `{"a":1}`, 404},
		{"/api/nope", `{"a":1}`, 404},
	}
	for _, c := range cases {
		resp, err := http.Post(h.url(c.path), "application/json",
			strings.NewReader(c.body))
		if err != nil {
			t.Fatalf("POST %s: %v", c.path, err)
		}
		raw, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			t.Fatalf("POST %s 响应读不回来: %v", c.path, readErr)
		}
		if resp.StatusCode != c.want {
			t.Fatalf("POST %s 状态码 = %d, want %d", c.path, resp.StatusCode, c.want)
		}
		if !bytes.Contains(raw, []byte("error")) {
			t.Fatalf("POST %s 响应体异常: %s", c.path, raw)
		}
	}
}

// TestIdentityDisguisedAsOpenCode 是默认行为：什么都没配，上游也该看到一个
// OpenCode CLI —— 这是这个代理能接上托管网关的前提。
func TestIdentityDisguisedAsOpenCode(t *testing.T) {
	h := setup(t, mockupstream.Config{})
	resp := h.post("/v1/chat/completions", map[string]any{
		"model":    "m",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("状态码 = %d", resp.StatusCode)
	}
	calls := h.mock.Calls()
	if len(calls) != 1 {
		t.Fatalf("上游收到 %d 次请求", len(calls))
	}
	got := calls[0].Headers
	if got["User-Agent"] != config.OpenCodeUA {
		t.Fatalf("UA = %q, 应为 %q", got["User-Agent"], config.OpenCodeUA)
	}
	if got["X-Opencode-Client"] != "cli" || got["X-Opencode-Project"] != "global" {
		t.Fatalf("身份头缺失: client=%q project=%q",
			got["X-Opencode-Client"], got["X-Opencode-Project"])
	}
	// 发了它 v2 网关会 403，不能有。
	if _, ok := got["X-Opencode-Request"]; ok {
		t.Fatal("不该发 X-Opencode-Request")
	}
	// 伪装身份不等于把 key 交出去：上游看到的仍是池里的 key。
	if got["Authorization"] != "Bearer oc_sk_main_1111" {
		t.Fatalf("Authorization = %q", got["Authorization"])
	}
}

// TestIdentityGenericMode 明确关掉伪装后，上游只看到本程序自己。
func TestIdentityGenericMode(t *testing.T) {
	h := setup(t, mockupstream.Config{}, "--client-identity", "generic")
	resp := h.post("/v1/chat/completions", map[string]any{
		"model":    "m",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, nil)
	_ = resp.Body.Close()

	got := h.mock.Calls()[0].Headers
	if got["User-Agent"] != config.UserAgent {
		t.Fatalf("UA = %q, 应为 %q", got["User-Agent"], config.UserAgent)
	}
	for name := range got {
		if strings.HasPrefix(strings.ToLower(name), "x-opencode-") {
			t.Fatalf("generic 模式不该带 %s", name)
		}
	}
}

// TestIdentityCustomOverrides 自定义 UA 与额外头必须真的出现在上游，
// 而且要能和默认身份共存。
func TestIdentityCustomOverrides(t *testing.T) {
	h := setup(t, mockupstream.Config{},
		"--client-ua", "my-agent/9.9",
		"--client-header", "x-org: acme")
	resp := h.post("/v1/chat/completions", map[string]any{
		"model":    "m",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, nil)
	_ = resp.Body.Close()

	got := h.mock.Calls()[0].Headers
	if got["User-Agent"] != "my-agent/9.9" {
		t.Fatalf("UA = %q", got["User-Agent"])
	}
	if got["X-Org"] != "acme" {
		t.Fatalf("X-Org = %q", got["X-Org"])
	}
	if got["X-Opencode-Client"] != "cli" {
		t.Fatal("自定义头不该把默认身份整套冲掉")
	}
}

// TestIdentityAppliesToModelsEndpoint 目录请求也走同一套身份：有的网关对
// /v1/models 同样做客户端校验，两套 UA 会显得不是同一个客户端。
func TestIdentityAppliesToModelsEndpoint(t *testing.T) {
	h := setup(t, mockupstream.Config{})
	// GET /api/models 只读本地缓存；真正打上游的是 POST /api/sync-models。
	resp, err := http.Post(h.url("/api/sync-models"), "application/json",
		strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.ReadAll(resp.Body)

	var models *mockupstream.Call
	for _, c := range h.mock.Calls() {
		if strings.HasSuffix(c.Path, "/models") {
			cc := c
			models = &cc
		}
	}
	if models == nil {
		t.Fatal("目录请求没打到上游")
	}
	if got := models.Headers["User-Agent"]; got != config.OpenCodeUA {
		t.Fatalf("目录请求的 UA = %q, 应为 %q", got, config.OpenCodeUA)
	}
	if got := models.Headers["X-Opencode-Client"]; got != "cli" {
		t.Fatalf("目录请求缺身份头: %v", models.Headers)
	}
}

// readUntilFinishLine 读到带 finish_reason 的 SSE 行就返回，模拟 WorkBuddy
// 收到终止帧后立刻关流的客户端行为。
func readUntilFinishLine(t *testing.T, resp *http.Response) {
	t.Helper()
	br := bufio.NewReader(resp.Body)
	for {
		line, err := br.ReadString('\n')
		if strings.Contains(line, `"finish_reason":"stop"`) {
			return
		}
		if err != nil {
			t.Fatalf("没读到 finish_reason 流就断了: %v", err)
		}
	}
}

func waitFinishedRow(t *testing.T, h *harness, wantStatus int64) map[string]any {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		rows := h.rows()
		if len(rows) == 1 && rows[0]["status"] != nil {
			if rows[0]["status"] != wantStatus {
				t.Fatalf("状态应记 %d, 得到 %v (%v)", wantStatus,
					rows[0]["status"], rows[0]["error"])
			}
			return rows[0]
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待状态 %d 落库超时", wantStatus)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestSplitFinishCoalescedToClient 复刻 eco 的分块：finish_reason 帧与 [DONE]
// 相隔一小段到达。代理应把它们合并成一次下发，客户端收到 finish_reason 就关流
// 也能正常记 200 且带上 usage。
func TestSplitFinishCoalescedToClient(t *testing.T) {
	h := setup(t, mockupstream.Config{
		SplitFinish: true, SplitFinishDelay: 10 * time.Millisecond,
		PromptTokens: 100, CachedTokens: 60, OutputTokens: 7,
	})
	req, _ := http.NewRequest("POST", h.url("/v1/chat/completions"),
		strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	readUntilFinishLine(t, resp)
	_ = resp.Body.Close()

	row := waitFinishedRow(t, h, 200)
	if row["output_tokens"] != int64(7) || row["prompt_tokens"] != int64(100) ||
		row["cached_tokens"] != int64(60) {
		t.Fatalf("合并尾帧后 usage 应完整落库: %v", row)
	}
}

// TestClientCloseAfterFinishStillRecordsSuccess 覆盖兜底分支：上游在
// finish_reason 之后拖得比 grace 还久才发 [DONE]，终止帧先被单独写出，客户端
// 收到后关流；随后写 [DONE] 失败也不能再把这次成功记成 499、丢 tokens。
func TestClientCloseAfterFinishStillRecordsSuccess(t *testing.T) {
	h := setup(t, mockupstream.Config{
		SplitFinish: true, SplitFinishDelay: 450 * time.Millisecond,
		PromptTokens: 120, CachedTokens: 80, OutputTokens: 9,
	})
	req, _ := http.NewRequest("POST", h.url("/v1/chat/completions"),
		strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	readUntilFinishLine(t, resp)
	_ = resp.Body.Close()

	row := waitFinishedRow(t, h, 200)
	if row["output_tokens"] != int64(9) || row["prompt_tokens"] != int64(120) ||
		row["cached_tokens"] != int64(80) {
		t.Fatalf("终止帧已送达的请求 usage 应按成功落库: %v", row)
	}
	if e, _ := row["error"].(string); e != "" {
		t.Fatalf("成功请求不该带错误信息: %q", e)
	}
}

// TestBurstResponseDecodeNotMeasured 覆盖"上游把整段回复攒到最后一次性下发"：
// 首字与末字同刻到达，gen=0，解码速度不可测，只能报端到端。
func TestBurstResponseDecodeNotMeasured(t *testing.T) {
	h := setup(t, mockupstream.Config{
		TTFTDelay: 40 * time.Millisecond, BurstContent: true,
		PromptTokens: 100, CachedTokens: 60, OutputTokens: 120,
	})
	req, _ := http.NewRequest("POST", h.url("/v1/chat/completions"),
		strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	row := waitFinishedRow(t, h, 200)
	if row["speed_tps"] != nil {
		t.Fatalf("整段一次性下发时不该记解码速度, 得到 %v", row["speed_tps"])
	}
	// 端到端与是否突发无关，必须还在。
	e2e, ok := row["speed_e2e_tps"].(float64)
	if !ok || e2e <= 0 {
		t.Fatalf("端到端速度应正常记录, 得到 %v", row["speed_e2e_tps"])
	}
	if row["output_tokens"] != int64(120) {
		t.Fatalf("usage 应照旧落库, 得到 %v", row["output_tokens"])
	}
}

// TestProgressiveDecodeMeasured 确认逐步下发时解码速度仍然算得出来，
// 且分母是"首条内容行→末条内容行"，不再包含首字等待。
func TestProgressiveDecodeMeasured(t *testing.T) {
	h := setup(t, mockupstream.Config{
		TTFTDelay: 40 * time.Millisecond, ChunkDelay: 40 * time.Millisecond,
		PromptTokens: 100, CachedTokens: 60, OutputTokens: 8,
	})
	req, _ := http.NewRequest("POST", h.url("/v1/chat/completions"),
		strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	row := waitFinishedRow(t, h, 200)
	tps, ok := row["speed_tps"].(float64)
	if !ok {
		t.Fatalf("逐步下发时应记解码速度, 得到 %v", row["speed_tps"])
	}
	// 3 个内容帧间隔 40ms，8 token -> 约 100 t/s（留够抖动余量）。
	if tps < 40 || tps > 250 {
		t.Fatalf("解码速度 = %.1f, 应在 40~250 t/s", tps)
	}
	// 解码速度不能超过端到端：后者分母更大，一定更小。
	if e2e, ok := row["speed_e2e_tps"].(float64); ok && tps < e2e {
		t.Fatalf("解码 %.1f 不该低于端到端 %.1f", tps, e2e)
	}
}

func TestHitTxtMatchesPanelFormat(t *testing.T) {
	// 面板 rateTxt 的规则: 最多 2 位小数、去掉末位 0。日志必须一致,
	// 否则 99.98% 在日志里是 100.0%, 面板上是 99.98%, 排查时先怀疑统计。
	cases := []struct {
		in   float64
		want string
	}{
		{100, "100"},
		{99.98, "99.98"},
		{99.9, "99.9"},
		{96.29, "96.29"},
		{58, "58"},
		{0, "0"},
	}
	for _, c := range cases {
		if got := hitTxt(c.in); got != c.want {
			t.Fatalf("hitTxt(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

// startFlakyConnectProxy 起一个最小 HTTP 代理：前 dropFirst 条 TCP 连接读完
// CONNECT 请求后直接断开（客户端在代理握手阶段拿到 EOF，模拟链路抖动），
// 之后的连接正常建立隧道转发。
func startFlakyConnectProxy(t *testing.T, dropFirst int32) (string, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var accepts atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				n := accepts.Add(1)
				br := bufio.NewReader(c)
				line, err := br.ReadString('\n')
				if err != nil {
					return
				}
				var target string
				if _, err := fmt.Sscanf(line, "CONNECT %s", &target); err != nil {
					return
				}
				for {
					h, err := br.ReadString('\n')
					if err != nil {
						return
					}
					if strings.TrimSpace(h) == "" {
						break
					}
				}
				if n <= dropFirst {
					return // 直接断开：客户端在 CONNECT 握手阶段看到 EOF
				}
				dst, err := net.Dial("tcp", target)
				if err != nil {
					_, _ = fmt.Fprint(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
					return
				}
				defer func() { _ = dst.Close() }()
				_, _ = fmt.Fprint(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
				go func() { _, _ = io.Copy(dst, br) }()
				_, _ = io.Copy(c, dst)
			}(conn)
		}
	}()
	return ln.Addr().String(), &accepts
}

// TestConnectRetrySucceedsEndToEnd 守住：建连阶段失败（代理 CONNECT 被断开、
// 请求字节从未发出）时，server 层自动重试后对下游就是一次正常 200 —— 不写
// 502、不记熔断失败、上游只收到 1 次请求；池指标按“请求”记：3 次尝试、2 次
// 重试、0 次失败、failure_rate=0。
func TestConnectRetrySucceedsEndToEnd(t *testing.T) {
	addr, accepts := startFlakyConnectProxy(t, 2)
	t.Setenv("UPSTREAM_PROXY", "http://"+addr)
	t.Setenv("UPSTREAM_PROXY_ENABLED", "1")
	h := setup(t, mockupstream.Config{}, "--breaker-threshold", "1", "--conn-retries", "2")

	resp := h.post("/v1/chat/completions", map[string]any{
		"model":    "deepseek-v4.1-flash",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, nil)
	body := readAll(t, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("重试成功后应返回 200, 得到 %d body=%s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "hello from mock") {
		t.Fatalf("响应体应来自上游: %s", body)
	}
	if calls := h.mock.Calls(); len(calls) != 1 {
		t.Fatalf("上游只该收到 1 次请求（前两次失败在代理握手阶段）, 实际 %d", len(calls))
	}
	if got := accepts.Load(); got != 3 {
		t.Fatalf("应尝试 3 次建连（1 次 + 2 次重试）, 实际 %d", got)
	}

	// 熔断器阈值 1：若重试前的失败被算进来会直接 open。
	st := h.client.Stats(h.opts.Endpoints.Messages)
	br := st["breaker"].(map[string]any)
	if br["state"] != "closed" || br["fails"].(int) != 0 {
		t.Fatalf("建连失败重试成功不该记熔断失败: %+v", br)
	}
	if st["requests"].(int64) != 3 || st["retries"].(int64) != 2 {
		t.Fatalf("尝试/重试计数不对: requests=%v retries=%v", st["requests"], st["retries"])
	}
	if st["failures"].(int64) != 0 || st["failure_rate"].(float64) != 0 {
		t.Fatalf("重试成功不该计失败: failures=%v failure_rate=%v", st["failures"], st["failure_rate"])
	}
	if row := waitFinishedRow(t, h, 200); row["status"] != int64(200) {
		t.Fatalf("落库状态应为 200: %v", row)
	}
}

// TestAdminKeySeparatesDashboardFromDownstream：公网部署的核心安全边界 ——
// 拿到下游 API 口令只能调 /v1/*，不能看面板、不能改上游 key 状态；
// /api/* 只认独立的管理口令。
func TestAdminKeySeparatesDashboardFromDownstream(t *testing.T) {
	h := setup(t, mockupstream.Config{},
		"--access-key", "api-secret", "--admin-key", "admin-secret")

	// 面板接口：下游口令 → 401；管理口令 → 200
	req, _ := http.NewRequest("GET", h.url("/api/summary?hours=1"), nil)
	req.Header.Set("Authorization", "Bearer api-secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("下游口令访问 /api 应 401, 得到 %d", resp.StatusCode)
	}

	req, _ = http.NewRequest("GET", h.url("/api/summary?hours=1"), nil)
	req.Header.Set("Authorization", "Bearer admin-secret")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("管理口令访问 /api 应 200, 得到 %d", resp.StatusCode)
	}

	// 改 key 状态的入口同样只认管理口令
	kid := keypool.Kid("oc_sk_main_1111")
	payload, _ := json.Marshal(map[string]any{"kid": kid, "action": "disable"})
	req, _ = http.NewRequest("POST", h.url("/api/keys"), bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer api-secret")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("下游口令改 key 状态应 401, 得到 %d", resp.StatusCode)
	}
	if e := h.keys.ByKid(kid); e.State == keypool.StateDisabled {
		t.Fatal("下游口令不该能停用上游 key")
	}

	// /v1/* 用下游口令正常；管理口令不当作下游口令用
	resp = h.post("/v1/chat/completions", map[string]any{
		"model":    "m",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, map[string]string{"Authorization": "Bearer api-secret"})
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("下游口令调 /v1 应 200, 得到 %d", resp.StatusCode)
	}
	resp = h.post("/v1/chat/completions", map[string]any{
		"model":    "m",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, map[string]string{"Authorization": "Bearer admin-secret"})
	_ = resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("管理口令不该能调 /v1, 得到 %d", resp.StatusCode)
	}

	// /health：匿名只回 {"ok":true}；带下游口令也不行；带管理口令才给全量
	for _, tc := range []struct {
		token  string
		detail bool
	}{{"", false}, {"api-secret", false}, {"admin-secret", true}} {
		req, _ := http.NewRequest("GET", h.url("/health"), nil)
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var health map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if health["ok"] != true {
			t.Fatalf("health ok != true: %v", health)
		}
		if health["app"] != config.AppName {
			t.Fatalf("/health 无论是否鉴权都应带 app 标识（端口探查认自己人）: %v", health)
		}
		_, hasPool := health["pool"]
		_, hasInst := health["instance"]
		if hasPool != tc.detail || hasInst != tc.detail {
			t.Fatalf("token=%q 时 /health 详情=%v, 期望 %v: %v",
				tc.token, hasPool || hasInst, tc.detail, health)
		}
	}
}

// TestDashboardFallsBackToAccessKeyWhenAdminUnset：没设管理口令时维持旧行为
// （面板沿用下游口令），但 /health 匿名同样只回 ok。
func TestDashboardFallsBackToAccessKeyWhenAdminUnset(t *testing.T) {
	h := setup(t, mockupstream.Config{}, "--access-key", "api-secret")
	req, _ := http.NewRequest("GET", h.url("/api/summary?hours=1"), nil)
	req.Header.Set("Authorization", "Bearer api-secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("未设管理口令时下游口令应可访问面板, 得到 %d", resp.StatusCode)
	}
	resp, err = http.Get(h.url("/health"))
	if err != nil {
		t.Fatal(err)
	}
	var health map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&health)
	_ = resp.Body.Close()
	if _, has := health["pool"]; has {
		t.Fatalf("匿名 /health 不该暴露内部信息: %v", health)
	}
}

// TestRequestTooLargeReturns413：请求体超过上限时回 413 而不是把内存打满。
func TestRequestTooLargeReturns413(t *testing.T) {
	h := setup(t, mockupstream.Config{}, "--max-request-mb", "1")
	big := strings.Repeat("a", 2<<20)
	resp := h.post("/v1/chat/completions", map[string]any{
		"model":    "m",
		"messages": []any{map[string]any{"role": "user", "content": big}},
	}, nil)
	body := readAll(t, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 413 {
		t.Fatalf("超大请求应 413, 得到 %d body=%s", resp.StatusCode, body[:min(len(body), 200)])
	}
	if !strings.Contains(string(body), "request body too large") {
		t.Fatalf("413 文案不对: %s", body)
	}
	if len(h.mock.Calls()) != 0 {
		t.Fatal("超大请求不该被发到上游")
	}
}

// TestUpstreamErrorsDoNotLeakEndpoint：对下游只回简短错误，不泄露上游地址。
func TestUpstreamErrorsDoNotLeakEndpoint(t *testing.T) {
	// 熔断打开时的 503 不带 endpoint
	h := setup(t, mockupstream.Config{Status: 503}, "--breaker-threshold", "1")
	body := map[string]any{
		"model":    "m",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}
	for i := 0; i < 2; i++ {
		resp := h.post("/v1/chat/completions", body, nil)
		data := readAll(t, resp.Body)
		_ = resp.Body.Close()
		if i == 1 {
			if resp.StatusCode != 503 {
				t.Fatalf("熔断后应 503, 得到 %d", resp.StatusCode)
			}
			if strings.Contains(string(data), "127.0.0.1") || strings.Contains(string(data), "/v1/chat") {
				t.Fatalf("响应泄露了上游地址: %s", data)
			}
			if !strings.Contains(string(data), "temporarily unavailable") {
				t.Fatalf("熔断文案不对: %s", data)
			}
		}
	}

	// 连接失败时的 502 不带 endpoint/底层错误
	h2 := setup(t, mockupstream.Config{})
	h2.opts.Endpoints.Chat = "http://127.0.0.1:1/v1/chat/completions"
	resp := h2.post("/v1/chat/completions", body, nil)
	data := readAll(t, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 502 {
		t.Fatalf("连接失败应 502, 得到 %d body=%s", resp.StatusCode, data)
	}
	if strings.Contains(string(data), "127.0.0.1") || strings.Contains(string(data), "dial tcp") {
		t.Fatalf("502 响应泄露了上游地址/底层错误: %s", data)
	}
	if !strings.Contains(string(data), "upstream request failed") {
		t.Fatalf("502 文案不对: %s", data)
	}
}

// TestSecurityHeaders：基础安全头 + 面板 CSP。
func TestSecurityHeaders(t *testing.T) {
	h := setup(t, mockupstream.Config{})
	for _, path := range []string{"/", "/health", "/api/summary"} {
		resp, err := http.Get(h.url(path))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s 缺 nosniff", path)
		}
		if resp.Header.Get("X-Frame-Options") != "DENY" {
			t.Fatalf("%s 缺 X-Frame-Options", path)
		}
		if resp.Header.Get("Referrer-Policy") != "no-referrer" {
			t.Fatalf("%s 缺 Referrer-Policy", path)
		}
		if path == "/" {
			csp := resp.Header.Get("Content-Security-Policy")
			if !strings.Contains(csp, "frame-ancestors 'none'") || !strings.Contains(csp, "default-src 'self'") {
				t.Fatalf("面板 CSP 不对: %q", csp)
			}
		}
	}
}

// TestPostRequiresJSONContentTypeAndSameOrigin 守住跨站简单请求防护：
// /v1/*、count_tokens 与 /api/sync-models 以前只看鉴权不看 Content-Type/Origin，
// 任意网页可以用 text/plain 发 no-cors POST 盗刷额度或触发上游同步。
func TestPostRequiresJSONContentTypeAndSameOrigin(t *testing.T) {
	h := setup(t, mockupstream.Config{})
	post := func(path, ctype, origin, body string) *http.Response {
		t.Helper()
		req, err := http.NewRequest("POST", h.url(path), strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		return resp
	}
	okBody := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
	for _, path := range []string{
		"/v1/chat/completions", "/v1/responses", "/v1/messages",
		"/v1/messages/count_tokens", "/api/sync-models",
	} {
		resp := post(path, "text/plain", "", okBody)
		_ = resp.Body.Close()
		if resp.StatusCode != 415 {
			t.Fatalf("%s text/plain 应 415, 得到 %d", path, resp.StatusCode)
		}
	}
	for _, path := range []string{"/v1/chat/completions", "/api/sync-models"} {
		resp := post(path, "application/json", "http://evil.example", okBody)
		_ = resp.Body.Close()
		if resp.StatusCode != 403 {
			t.Fatalf("%s 跨站 Origin 应 403, 得到 %d", path, resp.StatusCode)
		}
	}
	resp := post("/v1/chat/completions", "application/json", "null", okBody)
	_ = resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("Origin: null 应被拒, 得到 %d", resp.StatusCode)
	}
	// 同源 Origin（浏览器 POST 会带）与带 charset 的 JSON 必须放行
	resp = post("/v1/chat/completions", "application/json; charset=utf-8",
		h.proxy.URL, okBody)
	body := readAll(t, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("同源 JSON 应放行, 得到 %d body=%s", resp.StatusCode, body)
	}
	if n := len(h.mock.Calls()); n != 1 {
		t.Fatalf("被拒的跨站请求不该打到上游, 上游收到 %d 次", n)
	}
	if len(h.rows()) != 1 {
		t.Fatalf("被拒请求不该记账, 得到 %d 行", len(h.rows()))
	}
}

// TestUnauthorizedRequestDoesNotWriteConvPrefix：鉴权必须发生在读 body、
// 算会话指纹之前。否则开了访问口令，未认证的人也能让代理分配内存、解析
// 并往 conv_prefix 写行。
func TestUnauthorizedRequestDoesNotWriteConvPrefix(t *testing.T) {
	h := setup(t, mockupstream.Config{}, "--access-key", "s3cret")
	raw := `{"model":"m","messages":[{"role":"system","content":"sys"},{"role":"user","content":"hi"}]}`
	req, err := http.NewRequest("POST", h.url("/v1/chat/completions"), strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Conversation-ID", "conv-unauth")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("未认证应 401, 得到 %d", resp.StatusCode)
	}
	if n := len(h.mock.Calls()); n != 0 {
		t.Fatalf("未认证请求不该打到上游, 收到 %d 次", n)
	}
	if len(h.rows()) != 0 {
		t.Fatalf("未认证请求不该记账, 得到 %d 行", len(h.rows()))
	}
	cp, err := h.store.LoadConvPrefix()
	if err != nil {
		t.Fatal(err)
	}
	if len(cp) != 0 {
		t.Fatalf("未认证请求不该写 conv_prefix: %+v", cp)
	}
}

// TestStreamAbortRecords502AndBreakerFailure：上游吐一个 chunk 后断开，
// 不能被记成 200 成功，也不该漏掉熔断失败。
func TestStreamAbortRecords502AndBreakerFailure(t *testing.T) {
	h := setup(t, mockupstream.Config{AbortAfterFirstChunk: true},
		"--breaker-threshold", "5")
	resp := h.post("/v1/chat/completions", map[string]any{
		"model":    "m",
		"stream":   true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("响应头应已发出 200, 得到 %d", resp.StatusCode)
	}
	raw := readAll(t, resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(raw), "proxy stream aborted") {
		t.Fatalf("应在流里补 error 帧: %s", raw)
	}
	row := waitFinishedRow(t, h, 502)
	if errText, _ := row["error"].(string); !strings.Contains(errText, "stream aborted") {
		t.Fatalf("错误信息应记录 stream aborted: %v", row["error"])
	}
	br := h.client.Stats(h.opts.Endpoints.Chat)["breaker"].(map[string]any)
	if got, _ := br["fails"].(int); got < 1 {
		t.Fatalf("流中断应计入熔断失败: %+v", br)
	}
}

// TestHalfOpenBreakerNotStuckWhenNoKey：以前 /v1/models 先拿半开探测名额再
// 选 key；选不到 key 时直接回缓存，名额永不释放，熔断器永久卡半开。
func TestHalfOpenBreakerNotStuckWhenNoKey(t *testing.T) {
	h := setup(t, mockupstream.Config{},
		"--breaker-threshold", "1", "--breaker-open", "0.1")
	body := map[string]any{"model": "m",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	h.mock.SetStatus(503)
	resp := h.post("/v1/chat/completions", body, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != 503 {
		t.Fatalf("首次应 503, 得到 %d", resp.StatusCode)
	}
	// 停用全部 key：此时 pickKey 返回 nil
	for _, kid := range []string{keypool.Kid("oc_sk_main_1111"), keypool.Kid("oc_sk_backup_2222")} {
		if _, err := h.keys.SetState(kid, "disable"); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(150 * time.Millisecond) // 等熔断冷却到期
	resp, err := http.Get(h.url("/v1/models"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("没有 key 时模型列表应回本地缓存 200, 得到 %d", resp.StatusCode)
	}
	br := h.client.Stats(h.opts.Endpoints.Chat)["breaker"].(map[string]any)
	if br["state"] == "half_open" {
		t.Fatalf("选不到 key 的模型请求不该拿走半开探测名额: %+v", br)
	}
	modelsCalls := func() int {
		n := 0
		for _, c := range h.mock.Calls() {
			if strings.HasSuffix(c.Path, "/models") {
				n++
			}
		}
		return n
	}
	before := modelsCalls()
	// 恢复 key 与上游：下一次模型请求应能真正探测上游并把熔断关闭
	if _, err := h.keys.SetState(keypool.Kid("oc_sk_main_1111"), "enable"); err != nil {
		t.Fatal(err)
	}
	h.mock.SetStatus(0)
	resp, err = http.Get(h.url("/v1/models"))
	if err != nil {
		t.Fatal(err)
	}
	raw := readAll(t, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(raw), "deepseek-v4.1-flash") {
		t.Fatalf("恢复 key 后应能拉回模型目录: %d %s", resp.StatusCode, raw)
	}
	if modelsCalls() <= before {
		t.Fatal("恢复 key 后模型请求没能探测上游（半开探测名额被卡住了）")
	}
	br = h.client.Stats(h.opts.Endpoints.Chat)["breaker"].(map[string]any)
	if br["state"] != "closed" {
		t.Fatalf("探测成功后熔断应关闭: %+v", br)
	}
}

// TestRawBodyPassthroughAndBigIntegers：未改写的请求必须逐字节透传，
// 改写的请求（chat 流式注入 stream_options）大整数也不能经 float64 失真。
func TestRawBodyPassthroughAndBigIntegers(t *testing.T) {
	h := setup(t, mockupstream.Config{})
	raw := `{"model":"m","seed":9007199254740993,"temperature":1.50,"messages":[{"role":"user","content":"a<b&c"}]}`
	req, err := http.NewRequest("POST", h.url("/v1/chat/completions"), strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("非流式状态码 = %d", resp.StatusCode)
	}
	calls := h.mock.Calls()
	if len(calls) != 1 {
		t.Fatalf("上游收到 %d 次请求", len(calls))
	}
	if got := string(calls[0].RawBody); got != raw {
		t.Fatalf("未改写请求必须逐字节透传:\n got %s\nwant %s", got, raw)
	}

	rawStream := `{"model":"m","seed":9007199254740993,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	req, _ = http.NewRequest("POST", h.url("/v1/chat/completions"), strings.NewReader(rawStream))
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	calls = h.mock.Calls()
	if len(calls) != 2 {
		t.Fatalf("上游收到 %d 次请求", len(calls))
	}
	got := string(calls[1].RawBody)
	if !strings.Contains(got, `"seed":9007199254740993`) {
		t.Fatalf("改写后的请求体里大整数失真了: %s", got)
	}
	if !strings.Contains(got, `"include_usage":true`) {
		t.Fatalf("流式 chat 应注入 include_usage: %s", got)
	}
}

// TestDashboardExportUsesAuthorizedFetch：开了管理口令后 location.href
// 导航不会带 Authorization，导出必然 401；必须走 afetch 取 blob 下载。
func TestDashboardExportUsesAuthorizedFetch(t *testing.T) {
	h := setup(t, mockupstream.Config{}, "--access-key", "s3cret")
	resp, err := http.Get(h.url("/"))
	if err != nil {
		t.Fatal(err)
	}
	page := string(readAll(t, resp.Body))
	_ = resp.Body.Close()
	if strings.Contains(page, "location.href = '/api/export.csv") {
		t.Fatal("导出按钮不能再用 location.href 直接导航（不会带 Authorization 头）")
	}
	if !strings.Contains(page, "await afetch(url)") || !strings.Contains(page, "createObjectURL") {
		t.Fatal("导出按钮应通过 afetch 取响应并用 blob URL 触发下载")
	}
	if !strings.Contains(page, "headers:{'Content-Type':'application/json'}") {
		t.Fatal("面板同步模型按钮应带 JSON Content-Type 头")
	}
	// 服务端导出接口本身正常
	req, _ := http.NewRequest("GET", h.url("/api/export.csv?hours=24"), nil)
	req.Header.Set("Authorization", "Bearer s3cret")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	csvBody := readAll(t, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.HasPrefix(string(csvBody), "\ufeff") {
		t.Fatalf("带口令导出失败: %d %q", resp.StatusCode, csvBody)
	}
}
