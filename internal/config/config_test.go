package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// clearEnv 把与配置有关的环境变量全部清掉，避免开发机上真实的 .env / 环境
// 污染测试。t.Setenv 会在用例结束时自动还原。
func clearEnv(t *testing.T) {
	t.Helper()
	names := []string{
		"PORT", "HOST", "PROXY_DIR", "PROXY_NAME", "PROXY_INSTANCE_NAME",
		"METRICS_DB", "PROXY_SESSION_MODE", "PROXY_LOG", "PROXY_LOG_MODE",
		"PROXY_LOG_MAX_MB", "PROXY_LOG_BACKUPS", "PROXY_ACCESS_KEYS",
		"PROXY_ADMIN_KEYS", "PROXY_MAX_REQUEST_MB", "PROXY_RETENTION_DAYS",
		"PROXY_AUTO_PORT", "PROXY_AUTO_PORT_SPAN",
		"UPSTREAM_API_KEY", "UPSTREAM_API_KEYS", "OPENCODE_API_KEY",
		"OPENCODE_API_KEYS", "UPSTREAM_KEY_MODE", "OPENCODE_KEY_MODE",
		"UPSTREAM_PROVIDER", "UPSTREAM_SEND_SESSION_HEADER",
		"UPSTREAM_BASE_URL", "UPSTREAM_CHAT_URL", "UPSTREAM_URL",
		"OPENCODE_UPSTREAM", "UPSTREAM_RESPONSES_URL",
		"OPENCODE_UPSTREAM_RESPONSES", "UPSTREAM_MESSAGES_URL",
		"OPENCODE_UPSTREAM_MESSAGES", "UPSTREAM_GOOGLE_URL",
		"OPENCODE_UPSTREAM_GOOGLE", "UPSTREAM_MODELS_URL",
		"OPENCODE_UPSTREAM_MODELS", "UPSTREAM_PROXY",
		"UPSTREAM_PROXY_ENABLED", "UPSTREAM_TIMEOUT_CONNECT",
		"UPSTREAM_TIMEOUT_TTFT", "UPSTREAM_TIMEOUT_IDLE",
		"UPSTREAM_POOL_IDLE_SECONDS", "UPSTREAM_POOL_MAX_IDLE",
		"UPSTREAM_TCP_KEEPALIVE", "UPSTREAM_BREAKER_THRESHOLD",
		"UPSTREAM_BREAKER_OPEN_SECONDS", "UPSTREAM_HTTP2", "UPSTREAM_HTTP2_PING_SECONDS",
		"UPSTREAM_HTTP2_PING_TIMEOUT_SECONDS", "UPSTREAM_HTTP2_WRITE_TIMEOUT_SECONDS",
		"UPSTREAM_HTTP2_LARGE_MB", "UPSTREAM_HTTP3", "PROXY_NO_DOTENV",
		"PROXY_CLIENT_IDENTITY", "PROXY_CLIENT_UA", "PROXY_CLIENT_HEADERS",
	}
	for _, n := range names {
		t.Setenv(n, "")
		_ = os.Unsetenv(n)
	}
}

func parseOK(t *testing.T, args ...string) *Options {
	t.Helper()
	o, err := Parse(args)
	if err != nil {
		t.Fatalf("Parse(%v) 失败: %v", args, err)
	}
	return o
}

func TestDefaultEndpointsMatchOpenCodeTemplate(t *testing.T) {
	clearEnv(t)
	o := parseOK(t, "--dir", t.TempDir())
	if o.Provider != ProviderOpenCode {
		t.Fatalf("默认 provider = %q, 期望 opencode", o.Provider)
	}
	want := Endpoints{
		Chat:      "https://opencode.ai/inference/go/openai/v1/chat/completions",
		Responses: "https://opencode.ai/inference/go/openai/v1/responses",
		Messages:  "https://opencode.ai/inference/go/anthropic/v1/messages",
		Google:    "https://opencode.ai/inference/go/google/v1beta",
		Models:    "https://opencode.ai/inference/go/v1/models",
	}
	if o.Endpoints != want {
		t.Fatalf("默认端点不对:\n got %+v\nwant %+v", o.Endpoints, want)
	}
	// 默认端口刻意选冷门值，别在重构里悄悄改成 8080。
	if o.Port != DefaultPort {
		t.Fatalf("默认端口 = %d, 期望 %d", o.Port, DefaultPort)
	}
	if !o.SendSessionHeader {
		t.Fatal("opencode 上游必须默认发送 x-opencode-session")
	}
}

func TestGenericBaseFromEnv(t *testing.T) {
	clearEnv(t)
	t.Setenv("UPSTREAM_BASE_URL", "https://api.example.com/v1")
	o := parseOK(t, "--dir", t.TempDir())
	if o.Provider != ProviderGeneric {
		t.Fatalf("provider = %q, 期望 generic", o.Provider)
	}
	if o.Endpoints.Chat != "https://api.example.com/v1/chat/completions" {
		t.Fatalf("chat = %q", o.Endpoints.Chat)
	}
	if o.Endpoints.Messages != "https://api.example.com/v1/messages" {
		t.Fatalf("messages = %q", o.Endpoints.Messages)
	}
	if o.SendSessionHeader {
		t.Fatal("generic 上游默认不应发送 x-opencode-session（严格校验未知头的上游会 400）")
	}
}

func TestBaseNormalizesFullChatURL(t *testing.T) {
	clearEnv(t)
	t.Setenv("UPSTREAM_BASE_URL",
		"https://opencode.ai/inference/go/openai/v1/chat/completions")
	o := parseOK(t, "--dir", t.TempDir())
	if !o.BaseNormalized {
		t.Fatal("把完整 chat 地址填进 base 时应该被识别并改写")
	}
	if o.Endpoints.Chat != "https://opencode.ai/inference/go/openai/v1/chat/completions" {
		t.Fatalf("改写后拼出的 chat = %q", o.Endpoints.Chat)
	}
}

func TestExplicitURLWinsOverBase(t *testing.T) {
	clearEnv(t)
	t.Setenv("UPSTREAM_BASE_URL", "https://api.example.com/v1")
	t.Setenv("UPSTREAM_MESSAGES_URL", "https://anthropic.example.com/v1/messages")
	o := parseOK(t, "--dir", t.TempDir())
	if o.Endpoints.Messages != "https://anthropic.example.com/v1/messages" {
		t.Fatalf("显式 messages URL 没生效: %q", o.Endpoints.Messages)
	}
	// 只覆盖写了的那一个，其余仍从 base 推导。
	if o.Endpoints.Chat != "https://api.example.com/v1/chat/completions" {
		t.Fatalf("没写覆盖的端点不该变: %q", o.Endpoints.Chat)
	}
}

func TestLegacyVariablesStillWork(t *testing.T) {
	clearEnv(t)
	t.Setenv("OPENCODE_UPSTREAM", "https://gw.example.com/custom/chat/completions")
	o := parseOK(t, "--dir", t.TempDir())
	// 只设了老变量 => 升级上来的老配置，auto 必须继续按 OpenCode 处理，
	// 否则指向自搭网关时会突然丢掉会话头。
	if o.Provider != ProviderOpenCode {
		t.Fatalf("provider = %q, 期望 opencode", o.Provider)
	}
	if !o.SendSessionHeader {
		t.Fatal("老变量路径应当继续发送会话头")
	}
	if o.Endpoints.Chat != "https://gw.example.com/custom/chat/completions" {
		t.Fatalf("老变量的完整地址不该被改写: %q", o.Endpoints.Chat)
	}
	if o.Endpoints.Responses != "https://gw.example.com/custom/responses" {
		t.Fatalf("responses 推导 = %q", o.Endpoints.Responses)
	}
	if o.Endpoints.Messages != "https://gw.example.com/custom/messages" {
		t.Fatalf("messages 推导 = %q", o.Endpoints.Messages)
	}
}

func TestSiblingAndMessagesURL(t *testing.T) {
	cases := []struct{ in, sibling, messages, models string }{
		{
			"https://h/openai/v1/chat/completions",
			"https://h/openai/v1/responses",
			"https://h/anthropic/v1/messages",
			"https://h/openai/v1/models",
		},
		{
			"https://h/v1/chat/completions",
			"https://h/v1/responses",
			"https://h/v1/messages",
			"https://h/v1/models",
		},
		{
			"https://h/completions",
			"https://h/responses",
			"https://h/messages",
			"https://h/models",
		},
	}
	for _, c := range cases {
		if got := SiblingURL(c.in, "responses"); got != c.sibling {
			t.Errorf("SiblingURL(%q) = %q, want %q", c.in, got, c.sibling)
		}
		if got := MessagesURL(c.in); got != c.messages {
			t.Errorf("MessagesURL(%q) = %q, want %q", c.in, got, c.messages)
		}
		if got := ModelsURL(c.in); got != c.models {
			t.Errorf("ModelsURL(%q) = %q, want %q", c.in, got, c.models)
		}
	}
}

func TestProviderAutoInference(t *testing.T) {
	cases := []struct {
		url      string
		expected Provider
	}{
		{"https://opencode.ai/inference/go", ProviderOpenCode},
		{"https://api.opencode.ai/inference/go", ProviderOpenCode},
		{"https://gw.internal/inference/go", ProviderOpenCode},
		{"https://gw.internal/inference/go/", ProviderOpenCode},
		{"https://gw.internal/inference/go/openai/v1/chat/completions", ProviderOpenCode},
		{"https://api.commandcode.ai/provider/v1", ProviderCommandCode},
		{"https://commandcode.ai/provider/v1", ProviderCommandCode},
		{"https://gw.internal/provider/v1", ProviderGeneric}, // 路径不是 Command Code 独有, 不能按路径猜
		{"https://gw.internal/provider/v1/chat/completions", ProviderGeneric},
		{"https://api.example.com/v1", ProviderGeneric},
		{"http://127.0.0.1:45999/v1", ProviderGeneric},
	}
	for _, c := range cases {
		if got := ResolveProvider(c.url, "auto", false); got != c.expected {
			t.Errorf("ResolveProvider(%q) = %q, want %q", c.url, got, c.expected)
		}
	}
	// 显式值永远优先于推断
	if got := ResolveProvider("https://opencode.ai/x", "generic", false); got != ProviderGeneric {
		t.Errorf("显式 generic 被忽略了: %q", got)
	}
}

func TestSessionHeaderOverrides(t *testing.T) {
	clearEnv(t)
	t.Setenv("UPSTREAM_BASE_URL", "https://api.example.com/v1")
	o := parseOK(t, "--dir", t.TempDir(), "--session-header")
	if !o.SendSessionHeader {
		t.Fatal("--session-header 应强制发送")
	}
	o = parseOK(t, "--dir", t.TempDir(), "--no-session-header")
	if o.SendSessionHeader {
		t.Fatal("--no-session-header 应强制不发")
	}

	t.Setenv("UPSTREAM_BASE_URL", "https://opencode.ai/inference/go")
	t.Setenv("UPSTREAM_SEND_SESSION_HEADER", "0")
	o = parseOK(t, "--dir", t.TempDir())
	if o.SendSessionHeader {
		t.Fatal("UPSTREAM_SEND_SESSION_HEADER=0 应关掉会话头")
	}
	t.Setenv("UPSTREAM_SEND_SESSION_HEADER", "auto")
	o = parseOK(t, "--dir", t.TempDir())
	if !o.SendSessionHeader {
		t.Fatal("auto 时 opencode 上游应发送会话头")
	}
}

func TestCommandCodeProviderDefaults(t *testing.T) {
	clearEnv(t)
	t.Setenv("UPSTREAM_BASE_URL", "https://api.commandcode.ai/provider/v1")
	o := parseOK(t, "--dir", t.TempDir())
	if o.Provider != ProviderCommandCode {
		t.Fatalf("provider = %q, 期望 commandcode", o.Provider)
	}
	if o.Endpoints.Chat != "https://api.commandcode.ai/provider/v1/chat/completions" {
		t.Fatalf("chat = %q", o.Endpoints.Chat)
	}
	if o.Endpoints.Responses != "https://api.commandcode.ai/provider/v1/responses" {
		t.Fatalf("responses = %q", o.Endpoints.Responses)
	}
	if o.Endpoints.Messages != "https://api.commandcode.ai/provider/v1/messages" {
		t.Fatalf("messages = %q", o.Endpoints.Messages)
	}
	if o.Endpoints.Models != "https://api.commandcode.ai/provider/v1/models" {
		t.Fatalf("models = %q", o.Endpoints.Models)
	}
	if !o.SendSessionHeader {
		t.Fatal("commandcode 上游必须默认发送 CommandCode-Session-Id")
	}
	if o.SessionHeaderName != "CommandCode-Session-Id" {
		t.Fatalf("会话头名 = %q", o.SessionHeaderName)
	}
	// 显式开关同样能覆盖
	t.Setenv("UPSTREAM_SEND_SESSION_HEADER", "0")
	o = parseOK(t, "--dir", t.TempDir())
	if o.SendSessionHeader {
		t.Fatal("UPSTREAM_SEND_SESSION_HEADER=0 应关掉 commandcode 会话头")
	}
	// 显式 provider 在非 commandcode 域名上也能切过去
	clearEnv(t)
	t.Setenv("UPSTREAM_BASE_URL", "https://gw.internal/v1")
	o = parseOK(t, "--dir", t.TempDir(), "--upstream-provider", "commandcode")
	if o.Provider != ProviderCommandCode || !o.SendSessionHeader ||
		o.SessionHeaderName != "CommandCode-Session-Id" {
		t.Fatalf("显式 commandcode 没生效: provider=%q send=%v name=%q",
			o.Provider, o.SendSessionHeader, o.SessionHeaderName)
	}
	if o.Endpoints.Chat != "https://gw.internal/v1/chat/completions" {
		t.Fatalf("显式 commandcode 端点 = %q", o.Endpoints.Chat)
	}
}

func TestUpstreamProviderCLIRepinsEndpoints(t *testing.T) {
	clearEnv(t)
	t.Setenv("UPSTREAM_BASE_URL", "https://gw.internal")
	o := parseOK(t, "--dir", t.TempDir(), "--upstream-provider", "opencode")
	if o.Endpoints.Chat != "https://gw.internal/openai/v1/chat/completions" {
		t.Fatalf("命令行改 provider 后端点没重拼: %q", o.Endpoints.Chat)
	}
	if !o.SendSessionHeader {
		t.Fatal("改成 opencode 后会话头应自动打开")
	}
}

func TestPortAndDirResolution(t *testing.T) {
	clearEnv(t)
	t.Setenv("PORT", "46001")
	dir := t.TempDir()
	o := parseOK(t, "--dir", dir)
	if o.Port != 46001 {
		t.Fatalf("PORT 环境变量没生效: %d", o.Port)
	}
	if o.DBPath != filepath.Join(dir, "metrics.db") {
		t.Fatalf("默认库路径应在实例目录下: %q", o.DBPath)
	}
	if o.Name != filepath.Base(dir) {
		t.Fatalf("默认实例名应取目录名: %q", o.Name)
	}
	// 命令行 > 环境变量
	o = parseOK(t, "--dir", dir, "--port", "46002")
	if o.Port != 46002 {
		t.Fatalf("命令行端口没覆盖环境变量: %d", o.Port)
	}
}

func TestAccessKeysParsing(t *testing.T) {
	clearEnv(t)
	t.Setenv("PROXY_ACCESS_KEYS", "a, b\nc\n\n,,")
	o := parseOK(t, "--dir", t.TempDir())
	want := []string{"a", "b", "c"}
	if len(o.AccessKeys) != len(want) {
		t.Fatalf("口令数量 = %d, want %d (%v)", len(o.AccessKeys), len(want), o.AccessKeys)
	}
	for i := range want {
		if o.AccessKeys[i] != want[i] {
			t.Fatalf("口令[%d] = %q, want %q", i, o.AccessKeys[i], want[i])
		}
	}
	// --public 显式关掉
	o = parseOK(t, "--dir", t.TempDir(), "--public")
	if len(o.AccessKeys) != 0 {
		t.Fatalf("--public 应关掉鉴权: %v", o.AccessKeys)
	}
}

func TestAdminKeysAndMaxBodyParsing(t *testing.T) {
	clearEnv(t)
	t.Setenv("PROXY_ACCESS_KEYS", "api-1")
	t.Setenv("PROXY_ADMIN_KEYS", "adm-1, adm-2")
	t.Setenv("PROXY_MAX_REQUEST_MB", "32")
	o := parseOK(t, "--dir", t.TempDir())
	if len(o.AdminKeys) != 2 || o.AdminKeys[0] != "adm-1" || o.AdminKeys[1] != "adm-2" {
		t.Fatalf("管理口令解析不对: %v", o.AdminKeys)
	}
	if o.MaxBodyBytes != 32<<20 {
		t.Fatalf("请求体上限 = %d, want 32MiB", o.MaxBodyBytes)
	}
	// 命令行覆盖环境变量；越界值被钳到 [1, 1024]
	o = parseOK(t, "--dir", t.TempDir(), "--admin-key", "cli-adm", "--max-request-mb", "0")
	if len(o.AdminKeys) != 1 || o.AdminKeys[0] != "cli-adm" {
		t.Fatalf("--admin-key 应覆盖环境变量: %v", o.AdminKeys)
	}
	if o.MaxBodyBytes != 1<<20 {
		t.Fatalf("过小的请求体上限应钳到 1MiB: %d", o.MaxBodyBytes)
	}
	o = parseOK(t, "--dir", t.TempDir(), "--max-request-mb", "9999")
	if o.MaxBodyBytes != 1024<<20 {
		t.Fatalf("过大的请求体上限应钳到 1024MiB: %d", o.MaxBodyBytes)
	}
	// 不设管理口令时留空（由 server 回退到下游口令）
	clearEnv(t)
	o = parseOK(t, "--dir", t.TempDir())
	if len(o.AdminKeys) != 0 {
		t.Fatalf("未设管理口令应为空: %v", o.AdminKeys)
	}
}

// TestHTTP2Option 守住 HTTP/2 开关的默认值（关）与两种开启方式。
func TestHTTP2Option(t *testing.T) {
	clearEnv(t)
	o := parseOK(t, "--dir", t.TempDir())
	if o.HTTP2 {
		t.Fatal("未配置时 HTTP/2 必须默认关闭, 保持 HTTP/1.1 连接池")
	}
	t.Setenv("UPSTREAM_HTTP2", "1")
	o = parseOK(t, "--dir", t.TempDir())
	if !o.HTTP2 {
		t.Fatal("UPSTREAM_HTTP2=1 应开启 HTTP/2")
	}
	o = parseOK(t, "--dir", t.TempDir(), "--http2=false")
	if o.HTTP2 {
		t.Fatal("--http2=false 应覆盖环境变量")
	}
}

// TestHTTP2TuningOptions 守住 HTTP/2 探活 / 写超时的默认值、env 与 flag 覆盖及钳制。
func TestHTTP2TuningOptions(t *testing.T) {
	clearEnv(t)
	o := parseOK(t, "--dir", t.TempDir())
	if o.HTTP2Ping != 0 || o.HTTP2WriteTimeout != 0 {
		t.Fatalf("探活与写超时应默认关闭: ping=%v write=%v", o.HTTP2Ping, o.HTTP2WriteTimeout)
	}
	if o.HTTP2PingTimeout != 15*time.Second {
		t.Fatalf("ping 等待超时应默认 15s: %v", o.HTTP2PingTimeout)
	}

	t.Setenv("UPSTREAM_HTTP2", "1")
	t.Setenv("UPSTREAM_HTTP2_PING_SECONDS", "40")
	t.Setenv("UPSTREAM_HTTP2_PING_TIMEOUT_SECONDS", "10")
	t.Setenv("UPSTREAM_HTTP2_WRITE_TIMEOUT_SECONDS", "30")
	o = parseOK(t, "--dir", t.TempDir())
	if o.HTTP2Ping != 40*time.Second || o.HTTP2PingTimeout != 10*time.Second || o.HTTP2WriteTimeout != 30*time.Second {
		t.Fatalf("env 解析不对: ping=%v pingTimeout=%v write=%v", o.HTTP2Ping, o.HTTP2PingTimeout, o.HTTP2WriteTimeout)
	}

	o = parseOK(t, "--dir", t.TempDir(), "--http2-ping", "0", "--http2-ping-timeout", "0", "--http2-write-timeout", "-5")
	if o.HTTP2Ping != 0 || o.HTTP2WriteTimeout != 0 {
		t.Fatalf("0/负数应视为关闭: ping=%v write=%v", o.HTTP2Ping, o.HTTP2WriteTimeout)
	}
	if o.HTTP2PingTimeout != 15*time.Second {
		t.Fatalf("ping 等待超时传 0 应回落到 15s: %v", o.HTTP2PingTimeout)
	}
}

// TestHTTP2LargeBodyOption 守住大请求分流阈值：默认 3.5MB；env / flag 覆盖；
// 0 与负数表示关闭体积分流（所有请求都留在 h2）；过大值钳到 1024MB。
func TestHTTP2LargeBodyOption(t *testing.T) {
	clearEnv(t)
	o := parseOK(t, "--dir", t.TempDir())
	if o.HTTP2LargeBytes != 7<<19 {
		t.Fatalf("默认阈值应为 3.5MB: %d", o.HTTP2LargeBytes)
	}
	t.Setenv("UPSTREAM_HTTP2_LARGE_MB", "2.5")
	o = parseOK(t, "--dir", t.TempDir())
	if want := int64((2 << 20) + (512 << 10)); o.HTTP2LargeBytes != want {
		t.Fatalf("env 解析不对: %d, want %d", o.HTTP2LargeBytes, want)
	}
	o = parseOK(t, "--dir", t.TempDir(), "--http2-large-mb", "0")
	if o.HTTP2LargeBytes != 0 {
		t.Fatalf("--http2-large-mb 0 应关闭体积分流: %d", o.HTTP2LargeBytes)
	}
	o = parseOK(t, "--dir", t.TempDir(), "--http2-large-mb", "-3")
	if o.HTTP2LargeBytes != 0 {
		t.Fatalf("负数应按 0 处理: %d", o.HTTP2LargeBytes)
	}
	o = parseOK(t, "--dir", t.TempDir(), "--http2-large-mb", "9999")
	if o.HTTP2LargeBytes != 1024<<20 {
		t.Fatalf("过大应钳到 1024MB: %d", o.HTTP2LargeBytes)
	}
}

// TestHTTP3Option 守住 HTTP/3 开关：默认关；env/--http3 开启；配置了上游代理
// 时不能走 QUIC（UDP 过不了 CONNECT 隧道）—— 告警并忽略，不阻止启动。
func TestHTTP3Option(t *testing.T) {
	clearEnv(t)
	o := parseOK(t, "--dir", t.TempDir())
	if o.HTTP3 {
		t.Fatal("未配置时 HTTP/3 必须默认关闭")
	}

	t.Setenv("UPSTREAM_HTTP3", "1")
	o = parseOK(t, "--dir", t.TempDir())
	if !o.HTTP3 {
		t.Fatal("UPSTREAM_HTTP3=1 且无代理时应开启 HTTP/3")
	}
	o = parseOK(t, "--dir", t.TempDir(), "--http3=false")
	if o.HTTP3 {
		t.Fatal("--http3=false 应覆盖环境变量")
	}

	// 上游端点是 http://（QUIC 只承载 HTTPS）：同样忽略 HTTP/3 并告警。
	t.Setenv("UPSTREAM_BASE_URL", "http://127.0.0.1:8080/v1")
	o = parseOK(t, "--dir", t.TempDir())
	if o.HTTP3 {
		t.Fatal("上游端点非 https 时 HTTP/3 必须被忽略")
	}
	foundHTTPSWarn := false
	for _, w := range o.Warnings {
		if strings.Contains(w, "HTTP/3") && strings.Contains(w, "https") {
			foundHTTPSWarn = true
		}
	}
	if !foundHTTPSWarn {
		t.Fatalf("非 https 上游应给出 HTTP/3 告警, 得到 %v", o.Warnings)
	}
	t.Setenv("UPSTREAM_BASE_URL", "")

	// 配了上游代理：忽略 HTTP/3 并给出告警。
	o = parseOK(t, "--dir", t.TempDir(), "--upstream-proxy", "http://127.0.0.1:7890")
	if o.HTTP3 {
		t.Fatal("配置了上游代理时 HTTP/3 必须被忽略")
	}
	foundWarn := false
	for _, w := range o.Warnings {
		if strings.Contains(w, "HTTP/3") && strings.Contains(w, "代理") {
			foundWarn = true
		}
	}
	if !foundWarn {
		t.Fatalf("代理冲突应给出 HTTP/3 告警, 得到 %v", o.Warnings)
	}

	// 显式 --no-upstream-proxy 关掉代理后，--http3 生效。
	t.Setenv("UPSTREAM_PROXY", "http://127.0.0.1:7890")
	o = parseOK(t, "--dir", t.TempDir(), "--http3", "--no-upstream-proxy")
	if !o.HTTP3 {
		t.Fatal("--no-upstream-proxy 后 --http3 应生效")
	}
}

func TestProxyConfigParsing(t *testing.T) {
	clearEnv(t)
	t.Setenv("UPSTREAM_PROXY", "http://user:p%40ss@127.0.0.1:7890")
	o := parseOK(t, "--dir", t.TempDir())
	if !o.Proxy.Enabled || o.Proxy.IsSOCKS || o.Proxy.Port != 7890 {
		t.Fatalf("HTTP 代理解析不对: %+v", o.Proxy)
	}
	if o.Proxy.User != "user" || o.Proxy.Password != "p@ss" {
		t.Fatalf("代理凭据应做 URL 解码: %+v", o.Proxy)
	}
	if o.Proxy.AuthHeader() == "" {
		t.Fatal("带凭据的代理应生成 Proxy-Authorization")
	}

	t.Setenv("UPSTREAM_PROXY", "socks5://127.0.0.1:7891")
	o = parseOK(t, "--dir", t.TempDir())
	if !o.Proxy.IsSOCKS || o.Proxy.Port != 7891 {
		t.Fatalf("SOCKS5 代理解析不对: %+v", o.Proxy)
	}

	t.Setenv("UPSTREAM_PROXY", "socks5://127.0.0.1:7891")
	t.Setenv("UPSTREAM_PROXY_ENABLED", "0")
	o = parseOK(t, "--dir", t.TempDir())
	if o.Proxy.Enabled {
		t.Fatal("UPSTREAM_PROXY_ENABLED=0 应禁用代理但保留地址")
	}
	if o.Proxy.Label() == "未配置" {
		t.Fatal("禁用时横幅仍应显示地址")
	}

	// 裸 host:port 没写 scheme 时按 http 补全，不能静默变成"未配置"
	for _, raw := range []string{"127.0.0.1:7890", "localhost:7890"} {
		t.Setenv("UPSTREAM_PROXY", raw)
		t.Setenv("UPSTREAM_PROXY_ENABLED", "1")
		o = parseOK(t, "--dir", t.TempDir())
		if !o.Proxy.Enabled || o.Proxy.Port != 7890 {
			t.Fatalf("%q 应被识别为 http 代理: %+v", raw, o.Proxy)
		}
		wantHost := "127.0.0.1"
		if raw == "localhost:7890" {
			wantHost = "localhost"
		}
		if o.Proxy.Host != wantHost || o.Proxy.Scheme != "http" {
			t.Fatalf("%q 解析结果不对: %+v", raw, o.Proxy)
		}
		if len(o.Warnings) != 0 {
			t.Fatalf("合法的裸地址不该告警: %v", o.Warnings)
		}
	}
	// 真解析不出来时必须告警，而不是静默当未配置
	t.Setenv("UPSTREAM_PROXY", "http://%zz")
	o = parseOK(t, "--dir", t.TempDir())
	if len(o.Warnings) == 0 {
		t.Fatal("无法解析的 UPSTREAM_PROXY 应留下告警")
	}

	// https 代理：默认端口 443，scheme 保留给网络层做 TLS 握手
	t.Setenv("UPSTREAM_PROXY", "https://proxy.example")
	o = parseOK(t, "--dir", t.TempDir())
	if !o.Proxy.Enabled || o.Proxy.Scheme != "https" || o.Proxy.Port != 443 {
		t.Fatalf("https 代理解析不对: %+v", o.Proxy)
	}

	// 不支持的协议与非法端口必须告警并按未配置处理，不能静默回落
	for _, raw := range []string{"ftp://127.0.0.1:21", "http://127.0.0.1:99999",
		"http://127.0.0.1:abc"} {
		t.Setenv("UPSTREAM_PROXY", raw)
		o = parseOK(t, "--dir", t.TempDir())
		if o.Proxy.Enabled {
			t.Fatalf("%q 应被拒绝 (按未配置处理): %+v", raw, o.Proxy)
		}
		if len(o.Warnings) == 0 {
			t.Fatalf("%q 应留下告警", raw)
		}
	}
}

func TestRetentionDaysParsing(t *testing.T) {
	clearEnv(t)
	o := parseOK(t, "--dir", t.TempDir())
	if o.RetentionDays != 90 {
		t.Fatalf("默认保留天数 = %d, want 90", o.RetentionDays)
	}
	t.Setenv("PROXY_RETENTION_DAYS", "0")
	o = parseOK(t, "--dir", t.TempDir())
	if o.RetentionDays != 0 {
		t.Fatalf("0 应表示关闭清理: %d", o.RetentionDays)
	}
	o = parseOK(t, "--dir", t.TempDir(), "--retention-days", "-5")
	if o.RetentionDays != 0 {
		t.Fatalf("负值应钳到 0: %d", o.RetentionDays)
	}
}

func TestTimeoutsClampAndBadNumbers(t *testing.T) {
	clearEnv(t)
	t.Setenv("UPSTREAM_TIMEOUT_TTFT", "abc")
	o := parseOK(t, "--dir", t.TempDir())
	if o.TimeoutTTFT != 65*time.Second {
		t.Fatalf("坏数字应回落默认值: %v", o.TimeoutTTFT)
	}
	if len(o.Warnings) == 0 {
		t.Fatal("坏数字应留下一条警告")
	}
	o = parseOK(t, "--dir", t.TempDir(), "--timeout-connect", "0")
	if o.TimeoutConnect < 500*time.Millisecond {
		t.Fatalf("0 秒建连超时应被夹到下限: %v", o.TimeoutConnect)
	}
}

func TestDotEnvLoading(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	content := "\ufeff# 注释\n" +
		"PORT=46200\n" +
		"export HOST=0.0.0.0\n" +
		"UPSTREAM_API_KEYS=\"main=oc_sk_a, backup=oc_sk_b\"\n" +
		"PROXY_ACCESS_KEYS=pass#with#hash\n"
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	// 模拟"系统环境已有 PORT"，.env 不该覆盖它。
	t.Setenv("PORT", "46300")
	LoadDotEnv(dir)
	if got := os.Getenv("PORT"); got != "46300" {
		t.Fatalf("显式环境变量应优先于 .env: PORT=%q", got)
	}
	if got := os.Getenv("HOST"); got != "0.0.0.0" {
		t.Fatalf("export 前缀应被忽略: HOST=%q", got)
	}
	if got := os.Getenv("UPSTREAM_API_KEYS"); got != "main=oc_sk_a, backup=oc_sk_b" {
		t.Fatalf("引号应被剥掉: %q", got)
	}
	// 值里的 # 不是注释：口令里出现 # 很常见，截断它会造成"看起来设对了但
	// 永远对不上"的鉴权故障。
	if got := os.Getenv("PROXY_ACCESS_KEYS"); got != "pass#with#hash" {
		t.Fatalf("值里的 # 不该被截断: %q", got)
	}

	o := parseOK(t, "--dir", dir)
	if o.Port != 46300 {
		t.Fatalf("Parse 应使用环境里的端口: %d", o.Port)
	}
	if o.Host != "0.0.0.0" {
		t.Fatalf("Parse 应使用 .env 里的监听地址: %q", o.Host)
	}
}

func TestDotEnvDisabledByFlag(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env"),
		[]byte("PROXY_ACCESS_KEYS=should-not-load\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PROXY_NO_DOTENV", "1")
	if got := LoadDotEnv(dir); len(got) != 0 {
		t.Fatalf("PROXY_NO_DOTENV=1 时不该读 .env: %v", got)
	}
}

func TestHostKeyDistinguishesScheme(t *testing.T) {
	// 写 https://h 和 http://h 时端口都缺省，但它们是两个不同的目的地 ——
	// 判成同一台机器会拿错连接池的 TLS 标志。
	if HostKey("https://h/x") == HostKey("http://h/x") {
		t.Fatal("https 与 http 必须被当成不同的 host key")
	}
	if HostKey("https://H:443/x") != HostKey("https://h/y") {
		t.Fatal("显式 443 与缺省 443 应视为同一个")
	}
}
