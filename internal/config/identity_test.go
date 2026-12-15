package config

import (
	"strings"
	"testing"
)

// TestIdentityDefaultsToOpenCode 是这个功能的默认行为：不发任何配置，上游
// 看到的也应该是一个 OpenCode CLI。
func TestIdentityDefaultsToOpenCode(t *testing.T) {
	clearEnv(t)
	o := parseOK(t)
	if o.ClientIdentity != IdentityOpenCode {
		t.Fatalf("默认身份 = %q, 应为 opencode", o.ClientIdentity)
	}
	if got := o.ClientHeaders["User-Agent"]; got != OpenCodeUA {
		t.Fatalf("默认 UA = %q, 应为 %q", got, OpenCodeUA)
	}
	if got := o.ClientHeaders["X-Opencode-Client"]; got != "cli" {
		t.Fatalf("x-opencode-client = %q", got)
	}
	if got := o.ClientHeaders["X-Opencode-Project"]; got != "global" {
		t.Fatalf("x-opencode-project = %q", got)
	}
	// 这个头在 v2 网关会让匿名请求直接 403，绝不能默认带上。
	if _, ok := o.ClientHeaders["X-Opencode-Request"]; ok {
		t.Fatal("不该发 x-opencode-request")
	}
}

// TestIdentityGeneric 关掉伪装：只报自己的 UA，不带任何 x-opencode-*。
func TestIdentityGeneric(t *testing.T) {
	clearEnv(t)
	o := parseOK(t, "--client-identity", "generic")
	if got := o.ClientHeaders["User-Agent"]; got != UserAgent {
		t.Fatalf("generic UA = %q, 应为 %q", got, UserAgent)
	}
	for name := range o.ClientHeaders {
		if strings.HasPrefix(strings.ToLower(name), "x-opencode-") {
			t.Fatalf("generic 模式不该带 %s", name)
		}
	}
}

// TestIdentityAutoFollowsProvider auto 要跟着上游类型走：指向 opencode.ai 才伪装，
// 指向第三方网关就用本程序自己的身份。
func TestIdentityAutoFollowsProvider(t *testing.T) {
	t.Run("opencode", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("UPSTREAM_BASE_URL", "https://opencode.ai/inference/go")
		o := parseOK(t, "--client-identity", "auto")
		if o.Provider != ProviderOpenCode {
			t.Fatalf("provider = %v", o.Provider)
		}
		if o.ClientHeaders["User-Agent"] != OpenCodeUA {
			t.Fatalf("auto+opencode UA = %q", o.ClientHeaders["User-Agent"])
		}
	})
	t.Run("generic", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("UPSTREAM_BASE_URL", "https://gateway.example.com/v1")
		o := parseOK(t, "--client-identity", "auto")
		if o.ClientHeaders["User-Agent"] != UserAgent {
			t.Fatalf("auto+generic UA = %q", o.ClientHeaders["User-Agent"])
		}
		if _, ok := o.ClientHeaders["X-Opencode-Client"]; ok {
			t.Fatal("auto+generic 不该带 x-opencode-client")
		}
	})
}

// TestIdentityCustomUAAndHeaders 自定义 UA 与额外头要叠加在默认身份之上，
// 而不是替换掉整套。
func TestIdentityCustomUAAndHeaders(t *testing.T) {
	clearEnv(t)
	o := parseOK(t,
		"--client-ua", "my-agent/2.0",
		"--client-header", "x-org: acme",
		"--client-header", "x-team: infra",
	)
	if got := o.ClientHeaders["User-Agent"]; got != "my-agent/2.0" {
		t.Fatalf("UA = %q", got)
	}
	if got := o.ClientHeaders["X-Org"]; got != "acme" {
		t.Fatalf("x-org = %q", got)
	}
	if got := o.ClientHeaders["X-Team"]; got != "infra" {
		t.Fatalf("x-team = %q", got)
	}
	// 没被覆盖的默认头还在。
	if o.ClientHeaders["X-Opencode-Client"] != "cli" {
		t.Fatal("自定义头不该把默认身份整套冲掉")
	}
}

// TestIdentityCustomModeIsBare custom 模式不给任何默认身份，只发配置里写的。
func TestIdentityCustomModeIsBare(t *testing.T) {
	clearEnv(t)
	o := parseOK(t, "--client-identity", "custom", "--client-header", "x-org: acme")
	if _, ok := o.ClientHeaders["X-Opencode-Client"]; ok {
		t.Fatal("custom 模式不该自动带 opencode 指纹")
	}
	if o.ClientHeaders["User-Agent"] != UserAgent {
		t.Fatalf("custom 模式没给 UA 时应回落到本程序 UA, 实得 %q", o.ClientHeaders["User-Agent"])
	}
}

// TestIdentityEnvVar 环境变量要生效，且分号/换行都能分隔多个头。
func TestIdentityEnvVar(t *testing.T) {
	clearEnv(t)
	t.Setenv("PROXY_CLIENT_UA", "env-agent/1.0")
	t.Setenv("PROXY_CLIENT_HEADERS", "x-a: 1; x-b: 2\nX-C: 3")
	o := parseOK(t)
	if o.ClientHeaders["User-Agent"] != "env-agent/1.0" {
		t.Fatalf("env UA = %q", o.ClientHeaders["User-Agent"])
	}
	for name, want := range map[string]string{"X-A": "1", "X-B": "2", "X-C": "3"} {
		if got := o.ClientHeaders[name]; got != want {
			t.Fatalf("%s = %q, 应为 %q", name, got, want)
		}
	}
}

// TestIdentityRejectsSecrets 任何能改写上游凭据的头都必须被拒。
// 这不是洁癖：让客户端覆盖 Authorization，等于把口令送到上游并绕过 key 淘汰。
func TestIdentityRejectsSecrets(t *testing.T) {
	clearEnv(t)
	cases := []string{
		"Authorization: Bearer leaked",
		"x-api-key: leaked",
		"Host: evil.example.com",
		"Accept-Encoding: gzip",
		"Content-Length: 999",
	}
	for _, raw := range cases {
		if _, err := ParseIdentityHeaders(raw); err == nil {
			t.Fatalf("%q 应该被拒", raw)
		}
	}
}

// TestIdentityRejectsUAInList UA 值里常有 "; Win64)" 这种片段，放进按分号切
// 的列表会被切碎。所以引导用户走 --client-ua，并给出可执行的错误信息。
func TestIdentityRejectsUAInList(t *testing.T) {
	_, err := ParseIdentityHeaders("User-Agent: Mozilla/5.0 (Windows NT 10.0; Win64; x64)")
	if err == nil {
		t.Fatal("User-Agent 不该被接受")
	}
	if !strings.Contains(err.Error(), "--client-ua") {
		t.Fatalf("错误信息应指路 --client-ua: %v", err)
	}
}

// TestIdentityRejectsBadInput 畸形输入要给明确错误，而不是静默忽略。
func TestIdentityRejectsBadInput(t *testing.T) {
	clearEnv(t)
	if _, err := ParseIdentityHeaders("no-colon"); err == nil {
		t.Fatal("缺少冒号应报错")
	}
	if _, err := ParseIdentityHeaders(": empty-name"); err == nil {
		t.Fatal("空名字应报错")
	}
	if _, err := ParseIdentityHeaders("x-a:"); err == nil {
		t.Fatal("空值应报错")
	}
	if _, err := ParseIdentityHeaders("bad name: x"); err == nil {
		t.Fatal("非法头名应报错")
	}
	// 命令行里写坏了要让 Parse 直接失败，而不是带着半套身份跑起来。
	if _, err := Parse([]string{"--client-header", "oops"}); err == nil {
		t.Fatal("Parse 应把非法头传上来")
	}
}

// TestIdentityInvalidMode 模式写错要报错，不能悄悄退回默认。
func TestIdentityInvalidMode(t *testing.T) {
	clearEnv(t)
	if _, err := Parse([]string{"--client-identity", "chatgpt"}); err == nil {
		t.Fatal("未知身份模式应报错")
	}
}

// TestIdentityPresets 每个内置预设都要能解析出 UA，且该带指纹头的确实带了。
func TestIdentityPresets(t *testing.T) {
	clearEnv(t)
	cases := []struct {
		mode     string
		ua       string
		headers  map[string]string
		absentUA bool
	}{
		{mode: "opencode", ua: OpenCodeUA, headers: map[string]string{
			"X-Opencode-Client": "cli", "X-Opencode-Project": "global"}},
		{mode: "claude-code", ua: "claude-cli/2.1.327 (external, cli)", headers: map[string]string{
			"X-App": "cli", "Anthropic-Dangerous-Direct-Browser-Access": "true"}},
		{mode: "codex", ua: "codex_cli_rs/0.177.4", headers: map[string]string{
			"Originator": "codex_cli_rs", "Version": "0.177.4",
			"OpenAI-Beta": "responses=experimental"}},
		{mode: "cursor", ua: "Cursor/1.0.3"},
		{mode: "cline", ua: "Cline/3.0.74"},
		{mode: "roo-code", ua: "Roo-Code/3.0.0"},
		{mode: "kilo-code", ua: "kilo-code/7.8.27"},
		{mode: "pi", ua: "pi/1.5.2 (darwin; node; arm64)"},
		{mode: "omp", ua: "omp/18.22.2"},
		{mode: "trae", ua: "Trae/1.0.0"},
		{mode: "qoder", ua: "Qoder/1.0.0"},
		{mode: "codebuddy", ua: "CodeBuddy/1.0.0"},
		{mode: "workbuddy", ua: "WorkBuddy/1.0.0"},
		{mode: "antigravity", ua: "Antigravity/1.0.0"},
	}
	for _, c := range cases {
		t.Run(c.mode, func(t *testing.T) {
			o := parseOK(t, "--client-identity", c.mode)
			if got := o.ClientHeaders["User-Agent"]; got != c.ua {
				t.Fatalf("UA = %q, 应为 %q", got, c.ua)
			}
			for name, want := range c.headers {
				if got := o.ClientHeaders[name]; got != want {
					t.Fatalf("%s = %q, 应为 %q", name, got, want)
				}
			}
		})
	}
}

// TestIdentityPresetsCoverEveryName 表里的每个名字都必须真的能解析 —— 防止
// 文档列了一个不存在（或拼错）的预设名。
func TestIdentityPresetsCoverEveryName(t *testing.T) {
	clearEnv(t)
	for _, name := range PresetNames() {
		if name == IdentityAuto {
			continue // auto 依赖 provider，单独有用例
		}
		o, err := Parse([]string{"--dir", t.TempDir(), "--client-identity", name})
		if err != nil {
			t.Fatalf("%s 解析失败: %v", name, err)
		}
		if o.ClientHeaders["User-Agent"] == "" {
			t.Fatalf("%s 没有 UA", name)
		}
	}
}

// TestIdentityAliases 常见别名要能用：用户嘴里说的和配置里写的常常不一样。
func TestIdentityAliases(t *testing.T) {
	clearEnv(t)
	cases := map[string]string{
		"cc":        "claude-cli/2.1.327 (external, cli)",
		"claude":    "claude-cli/2.1.327 (external, cli)",
		"agy":       "Antigravity/1.0.0",
		"roo":       "Roo-Code/3.0.0",
		"codex-cli": "codex_cli_rs/0.177.4",
	}
	for alias, want := range cases {
		o := parseOK(t, "--client-identity", alias)
		if got := o.ClientHeaders["User-Agent"]; got != want {
			t.Fatalf("%s -> %q, 应为 %q", alias, got, want)
		}
	}
}

// TestIdentityUnknownPreset 拼错名字要报错并列出可用值，而不是静默退回默认。
// 静默退回最坑：你以为在装 Trae，实际发的是 opencode。
func TestIdentityUnknownPreset(t *testing.T) {
	clearEnv(t)
	_, err := Parse([]string{"--dir", t.TempDir(), "--client-identity", "trae-cli"})
	if err == nil {
		t.Fatal("未知预设应报错")
	}
	for _, want := range []string{"trae", "claude-code", "workbuddy"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("错误信息应列出 %s: %v", want, err)
		}
	}
}

// TestIdentityPresetOverriddenByUA 预设 + 显式 UA 的组合：UA 换掉，指纹头保留。
// 这是实际最常用的用法（装了新版本，只把版本号改掉）。
func TestIdentityPresetOverriddenByUA(t *testing.T) {
	clearEnv(t)
	o := parseOK(t, "--client-identity", "claude-code",
		"--client-ua", "claude-cli/2.2.0 (external, cli)")
	if o.ClientHeaders["User-Agent"] != "claude-cli/2.2.0 (external, cli)" {
		t.Fatalf("UA = %q", o.ClientHeaders["User-Agent"])
	}
	if o.ClientHeaders["X-App"] != "cli" {
		t.Fatal("换 UA 不该丢掉预设的指纹头")
	}
}
