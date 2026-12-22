package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Jayvinz/simple-llm-router/internal/config"
	"github.com/Jayvinz/simple-llm-router/internal/mockupstream"
	"github.com/Jayvinz/simple-llm-router/internal/usage"
)

func postRaw(t *testing.T, h *harness, path, raw string, header map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest("POST", h.url(path), strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	return resp
}

func TestGoogleGenerateContentPassthroughAndUsage(t *testing.T) {
	h := setup(t, mockupstream.Config{CachedTokens: 600, PromptTokens: 1000})
	raw := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"temperature":0.50}}`
	resp := postRaw(t, h, "/v1beta/models/gemini-4-argon:generateContent", raw, nil)
	body := readAll(t, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("状态码 = %d, %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "usageMetadata") {
		t.Fatalf("响应应原样透传上游 Gemini JSON: %s", body)
	}
	calls := h.mock.Calls()
	if len(calls) != 1 {
		t.Fatalf("上游收到 %d 次请求", len(calls))
	}
	if !strings.HasSuffix(calls[0].Path, "/v1beta/models/gemini-4-argon:generateContent") {
		t.Fatalf("上游落点 = %q", calls[0].Path)
	}
	if string(calls[0].RawBody) != raw {
		t.Fatalf("请求体必须逐字节透传:\n got %s\nwant %s", calls[0].RawBody, raw)
	}
	if calls[0].Auth != "Bearer oc_sk_main_1111" {
		t.Fatalf("上游 key = %q", calls[0].Auth)
	}
	if calls[0].Model != "gemini-4-argon" {
		t.Fatalf("mock 解析到的模型 = %q", calls[0].Model)
	}
	rows := h.rows()
	if len(rows) != 1 {
		t.Fatalf("应记一行请求, 实际 %d", len(rows))
	}
	r := rows[0]
	if r["protocol"] != "google" || r["model"] != "gemini-4-argon" {
		t.Fatalf("记账字段不对: protocol=%v model=%v", r["protocol"], r["model"])
	}
	if r["prompt_tokens"] != int64(1000) || r["cached_tokens"] != int64(600) ||
		r["output_tokens"] != int64(7) {
		t.Fatalf("token 记账不对: %+v", r)
	}
	if r["list_cost_usd"] == nil || r["billing_source"] != "go" {
		t.Fatalf("费用字段没解析: %+v", r)
	}
}

func TestGoogleStreamGenerateContentSSE(t *testing.T) {
	h := setup(t, mockupstream.Config{CachedTokens: 200, PromptTokens: 500})
	resp := postRaw(t, h,
		"/v1beta/models/gemini-4-argon:streamGenerateContent?alt=sse",
		`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, nil)
	body := readAll(t, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("状态码 = %d, %s", resp.StatusCode, body)
	}
	if !strings.Contains(resp.Header.Get("Content-Type"), "event-stream") {
		t.Fatalf("Content-Type = %q", resp.Header.Get("Content-Type"))
	}
	if !strings.Contains(string(body), "data:") || !strings.Contains(string(body), "hello") {
		t.Fatalf("SSE 没原样转发: %s", body)
	}
	calls := h.mock.Calls()
	if len(calls) != 1 {
		t.Fatalf("上游收到 %d 次请求", len(calls))
	}
	if !strings.HasSuffix(calls[0].Path, "/models/gemini-4-argon:streamGenerateContent") {
		t.Fatalf("上游落点 = %q", calls[0].Path)
	}
	if calls[0].RawQuery != "alt=sse" {
		t.Fatalf("alt=sse 查询串丢了: %q", calls[0].RawQuery)
	}
	if !calls[0].Stream {
		t.Fatal("streamGenerateContent 应按流式处理")
	}
	rows := h.rows()
	if len(rows) != 1 {
		t.Fatalf("应记一行, 实际 %d", len(rows))
	}
	r := rows[0]
	if r["stream"] != int64(1) || r["protocol"] != "google" {
		t.Fatalf("流式标记/协议不对: %+v", r)
	}
	if r["prompt_tokens"] != int64(500) || r["cached_tokens"] != int64(200) ||
		r["output_tokens"] != int64(7) {
		t.Fatalf("流式 usage 没从 usageMetadata 扫到: %+v", r)
	}
	if r["ttft_ms"] == nil {
		t.Fatal("流式应记录首字延迟")
	}
}

func TestGoogleInteractionsAndAliasPath(t *testing.T) {
	h := setup(t, mockupstream.Config{CachedTokens: 300, PromptTokens: 1000})
	resp := h.post("/v1beta/interactions", map[string]any{
		"model": "gemini-4-argon", "input": "say hi",
	}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("interactions 状态码 = %d, %s", resp.StatusCode, readAll(t, resp.Body))
	}
	_ = resp.Body.Close()

	// /google/v1beta 是与上游同形的别名；流式由 body.stream 决定。
	resp = h.post("/google/v1beta/interactions", map[string]any{
		"model": "gemini-4-argon", "input": "say hi", "stream": true,
	}, nil)
	streamBody := readAll(t, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("别名 interactions 状态码 = %d, %s", resp.StatusCode, streamBody)
	}
	if !strings.Contains(string(streamBody), "step.delta") ||
		!strings.Contains(string(streamBody), "interaction.completed") {
		t.Fatalf("interactions SSE 没原样转发: %s", streamBody)
	}

	calls := h.mock.Calls()
	if len(calls) != 2 {
		t.Fatalf("上游收到 %d 次请求", len(calls))
	}
	for _, c := range calls {
		if !strings.HasSuffix(c.Path, "/interactions") {
			t.Fatalf("interactions 上游落点 = %q", c.Path)
		}
		if c.Model != "gemini-4-argon" {
			t.Fatalf("模型应从 body.model 取: %q", c.Model)
		}
	}
	if calls[1].Stream != true {
		t.Fatal("body.stream=true 应识别为流式")
	}
	rows := h.rows()
	if len(rows) != 2 {
		t.Fatalf("应记两行, 实际 %d", len(rows))
	}
	for _, r := range rows {
		if r["protocol"] != "google" || r["model"] != "gemini-4-argon" {
			t.Fatalf("记账字段不对: %+v", r)
		}
		if r["prompt_tokens"] != int64(1000) || r["cached_tokens"] != int64(300) ||
			r["output_tokens"] != int64(7) {
			t.Fatalf("interactions usage 没解析: %+v", r)
		}
	}
}

func TestGoogleAuthVariantsAndKeyNotLeaked(t *testing.T) {
	h := setup(t, mockupstream.Config{RequireKey: "oc_sk_main_1111"},
		"--access-key", "s3cret")

	resp := postRaw(t, h, "/v1beta/models/gemini-4-argon:generateContent",
		`{"contents":[{"parts":[{"text":"hi"}]}]}`, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("无口令状态码 = %d, want 401", resp.StatusCode)
	}

	// @ai-sdk/google 默认把 key 放在 x-goog-api-key。
	resp = postRaw(t, h, "/v1beta/models/gemini-4-argon:generateContent",
		`{"contents":[{"parts":[{"text":"hi"}]}]}`,
		map[string]string{"x-goog-api-key": "s3cret"})
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("x-goog-api-key 鉴权状态码 = %d", resp.StatusCode)
	}

	// curl 风格 ?key=。
	resp = postRaw(t, h, "/v1beta/models/gemini-4-argon:generateContent?key=s3cret",
		`{"contents":[{"parts":[{"text":"hi"}]}]}`, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("?key= 鉴权状态码 = %d", resp.StatusCode)
	}

	resp = postRaw(t, h, "/v1beta/models/gemini-4-argon:generateContent",
		`{"contents":[{"parts":[{"text":"hi"}]}]}`,
		map[string]string{"Authorization": "Bearer s3cret"})
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("Bearer 鉴权状态码 = %d", resp.StatusCode)
	}

	// 畸形查询串（ParseQuery 会失败）：兜底过滤也必须剥掉 key，不能原样转发。
	for _, q := range []string{"alt=sse&key=s3cret&x=%zz", "alt=sse&key=s3cret&a=1;b=2"} {
		resp = postRaw(t, h, "/v1beta/models/gemini-4-argon:generateContent?"+q,
			`{"contents":[{"parts":[{"text":"hi"}]}]}`, nil)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("畸形查询串 %q 状态码 = %d, want 200", q, resp.StatusCode)
		}
	}

	calls := h.mock.Calls()
	if len(calls) != 5 {
		t.Fatalf("上游收到 %d 次请求", len(calls))
	}
	for _, c := range calls {
		if c.Auth != "Bearer oc_sk_main_1111" {
			t.Fatalf("上游应始终用池里的 key, 得到 %q", c.Auth)
		}
		if c.Headers["X-Goog-Api-Key"] != "" {
			t.Fatalf("客户端 x-goog-api-key 绝不能透传: %v", c.Headers)
		}
		if strings.Contains(c.RawQuery, "key=") {
			t.Fatalf("客户端 ?key= 绝不能透传: %q", c.RawQuery)
		}
	}
	if calls[3].RawQuery != "alt=sse&x=%zz" || calls[4].RawQuery != "alt=sse&a=1;b=2" {
		t.Fatalf("畸形查询串应只剥掉 key: %q / %q", calls[3].RawQuery, calls[4].RawQuery)
	}
}

func TestGoogleSuffixTraversalBlocked(t *testing.T) {
	h := setup(t, mockupstream.Config{})

	get, err := http.NewRequest("GET", h.url("/v1beta/models/../../api/summary"), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(get)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("GET 穿越路径状态码 = %d, want 404", resp.StatusCode)
	}

	post, err := http.NewRequest("POST",
		h.url("/v1beta/models/../../openai/v1/chat/completions:generateContent"),
		strings.NewReader(`{"contents":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	post.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(post)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("POST 穿越路径状态码 = %d, want 404", resp.StatusCode)
	}
	if len(h.mock.Calls()) != 0 {
		t.Fatalf("穿越路径不该打到上游: %d 次", len(h.mock.Calls()))
	}
}

func TestGoogleTransparentEndpointsRequireAccessKey(t *testing.T) {
	h := setup(t, mockupstream.Config{}, "--access-key", "s3cret")

	do := func(method, path, key string) int {
		t.Helper()
		req, err := http.NewRequest(method, h.url(path), nil)
		if err != nil {
			t.Fatal(err)
		}
		if key != "" {
			req.Header.Set("x-goog-api-key", key)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	// 未带口令：GET / DELETE / countTokens 都必须 401，且不打上游。
	if code := do("GET", "/v1beta/models", ""); code != 401 {
		t.Fatalf("未认证 GET /v1beta/models = %d, want 401", code)
	}
	if code := do("DELETE", "/v1beta/files/abc", ""); code != 401 {
		t.Fatalf("未认证 DELETE /v1beta/files/abc = %d, want 401", code)
	}
	resp := postRaw(t, h, "/v1beta/models/gemini-4-argon:countTokens",
		`{"contents":[]}`, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("未认证 countTokens = %d, want 401", resp.StatusCode)
	}
	if len(h.mock.Calls()) != 0 {
		t.Fatalf("未认证的透明调用不该打到上游: %d 次", len(h.mock.Calls()))
	}

	// 带 x-goog-api-key 的透明调用放行（含 DELETE 路由）。
	if code := do("GET", "/v1beta/models", "s3cret"); code != 200 {
		t.Fatalf("已认证 GET /v1beta/models = %d, want 200", code)
	}
	if code := do("DELETE", "/v1beta/files/abc", "s3cret"); code != 200 {
		t.Fatalf("已认证 DELETE /v1beta/files/abc = %d, want 200", code)
	}
	if len(h.mock.Calls()) != 2 {
		t.Fatalf("透明调用应打到上游 2 次, 实际 %d", len(h.mock.Calls()))
	}
}

// 上游鉴权头：Google 官方 API 把 Bearer 当 OAuth 令牌（API key 放进去直接
// 401），只认 x-goog-api-key；OpenCode 网关与通用中转站照旧 Bearer。
func TestGoogleUpstreamAuthHeader(t *testing.T) {
	req := httptest.NewRequest("POST", "/v1beta/models/x:generateContent", nil)
	cases := []struct {
		name     string
		google   string
		wantAuth string
		wantKey  string
	}{
		{"OpenCode 网关", "https://opencode.ai/inference/go/google/v1beta",
			"Bearer k", ""},
		{"通用中转站", "https://relay.example.com/v1beta", "Bearer k", ""},
		{"Google 官方 API", "https://generativelanguage.googleapis.com/v1beta",
			"", "k"},
	}
	for _, c := range cases {
		s := &Server{opts: &config.Options{Endpoints: config.Endpoints{Google: c.google}}}
		h := s.upstreamHeaders(req, usage.ProtoGoogle, "k", "sid", false)
		if h["Authorization"] != c.wantAuth || h["x-goog-api-key"] != c.wantKey {
			t.Errorf("%s: Authorization=%q x-goog-api-key=%q",
				c.name, h["Authorization"], h["x-goog-api-key"])
		}
	}
}

func TestGoogleCountTokensAndModelsNotRecorded(t *testing.T) {
	h := setup(t, mockupstream.Config{})
	resp := h.post("/v1beta/models/gemini-4-argon:countTokens", map[string]any{
		"contents": []any{map[string]any{"parts": []any{map[string]any{"text": "x"}}}},
	}, nil)
	body := readAll(t, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "totalTokens") {
		t.Fatalf("countTokens 透传失败: %d %s", resp.StatusCode, body)
	}
	resp, err := http.Get(h.url("/v1beta/models"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET /v1beta/models 状态码 = %d", resp.StatusCode)
	}
	if len(h.rows()) != 0 {
		t.Fatalf("countTokens / models 不该进指标库: %d 行", len(h.rows()))
	}
	calls := h.mock.Calls()
	if len(calls) != 2 {
		t.Fatalf("上游收到 %d 次请求", len(calls))
	}
	if !strings.HasSuffix(calls[0].Path, "/models/gemini-4-argon:countTokens") {
		t.Fatalf("countTokens 落点 = %q", calls[0].Path)
	}
}

func TestGoogleSessionHeaderSentForOpenCodeProvider(t *testing.T) {
	h := setup(t, mockupstream.Config{},
		"--upstream-provider", "opencode")
	turn1 := map[string]any{
		"contents": []any{map[string]any{
			"role": "user", "parts": []any{map[string]any{"text": "hi"}}}},
	}
	turn2 := map[string]any{
		"contents": []any{
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "hi"}}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"text": "hello"}}},
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "again"}}},
		},
	}
	for _, body := range []map[string]any{turn1, turn2} {
		resp := h.post("/v1beta/models/gemini-4-argon:generateContent", body,
			map[string]string{"X-Conversation-ID": "conv-1"})
		if resp.StatusCode != 200 {
			t.Fatalf("状态码 = %d, %s", resp.StatusCode, readAll(t, resp.Body))
		}
		_ = resp.Body.Close()
	}
	calls := h.mock.Calls()
	if len(calls) != 2 {
		t.Fatalf("上游收到 %d 次请求", len(calls))
	}
	if !strings.HasSuffix(calls[0].Path, "/google/v1beta/models/gemini-4-argon:generateContent") {
		t.Fatalf("opencode 模板落点 = %q", calls[0].Path)
	}
	if !strings.HasPrefix(calls[0].Session, "ses_") {
		t.Fatalf("opencode 上游必须收到 x-opencode-session: %q", calls[0].Session)
	}
	if calls[0].Session != calls[1].Session {
		t.Fatalf("同一会话的 sid 漂移了: %q -> %q", calls[0].Session, calls[1].Session)
	}
}

// 确认原始请求体里的大整数/空白不会被重新序列化（Google 请求体里没有
// session 字段，所以必须逐字节透传）。
func TestGoogleRawBodyBigIntegers(t *testing.T) {
	h := setup(t, mockupstream.Config{})
	raw := `{"contents":[{"parts":[{"text":"a<b&c"}]}],"generationConfig":{"seed":9007199254740993,"temperature":1.50}}`
	resp := postRaw(t, h, "/v1beta/models/gemini-4-argon:generateContent", raw, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("状态码 = %d", resp.StatusCode)
	}
	calls := h.mock.Calls()
	if len(calls) != 1 || !bytes.Equal(calls[0].RawBody, []byte(raw)) {
		t.Fatalf("Google 请求体应逐字节透传: %s", calls[0].RawBody)
	}
}
