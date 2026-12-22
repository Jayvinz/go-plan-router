package config

import "testing"

func TestGoogleEndpointsFromBaseAndOverride(t *testing.T) {
	clearEnv(t)
	t.Setenv("UPSTREAM_BASE_URL", "https://api.example.com/v1")
	o := parseOK(t, "--dir", t.TempDir())
	if o.Endpoints.Google != "https://api.example.com/v1beta" {
		t.Fatalf("generic base /v1 的 google 根地址 = %q", o.Endpoints.Google)
	}

	t.Setenv("UPSTREAM_BASE_URL", "https://generativelanguage.googleapis.com/v1beta")
	o = parseOK(t, "--dir", t.TempDir())
	if o.Endpoints.Google != "https://generativelanguage.googleapis.com/v1beta" {
		t.Fatalf("base 已是 /v1beta 时不该重复拼接: %q", o.Endpoints.Google)
	}

	t.Setenv("UPSTREAM_GOOGLE_URL", "https://gw.example.com/google/v1beta")
	o = parseOK(t, "--dir", t.TempDir())
	if o.Endpoints.Google != "https://gw.example.com/google/v1beta" {
		t.Fatalf("显式 UPSTREAM_GOOGLE_URL 没生效: %q", o.Endpoints.Google)
	}

	// OpenCode 模板：<base>/google/v1beta。
	t.Setenv("UPSTREAM_GOOGLE_URL", "")
	t.Setenv("UPSTREAM_BASE_URL", "https://gw.internal")
	o = parseOK(t, "--dir", t.TempDir(), "--upstream-provider", "opencode")
	if o.Endpoints.Google != "https://gw.internal/google/v1beta" {
		t.Fatalf("opencode 模板 google = %q", o.Endpoints.Google)
	}
}

func TestGoogleURLDerivation(t *testing.T) {
	cases := []struct{ in, want string }{
		{
			"https://opencode.ai/inference/go/openai/v1/chat/completions",
			"https://opencode.ai/inference/go/google/v1beta",
		},
		{
			"https://h/v1/chat/completions",
			"https://h/v1beta",
		},
		{
			"https://h/completions",
			"https://h/v1beta",
		},
		{
			"https://gw.example.com/custom/chat/completions",
			"https://gw.example.com/custom/v1beta",
		},
	}
	for _, c := range cases {
		if got := GoogleURL(c.in); got != c.want {
			t.Errorf("GoogleURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	// 只设 chat URL 时，其余端点照旧推导；Google 也跟着推出来。
	clearEnv(t)
	t.Setenv("UPSTREAM_CHAT_URL", "https://opencode.ai/inference/go/openai/v1/chat/completions")
	o := parseOK(t, "--dir", t.TempDir())
	if o.Endpoints.Google != "https://opencode.ai/inference/go/google/v1beta" {
		t.Fatalf("从 chat URL 推导的 google = %q", o.Endpoints.Google)
	}
}

func TestNormalizeBaseStripsGooglePrefix(t *testing.T) {
	clearEnv(t)
	t.Setenv("UPSTREAM_BASE_URL", "https://opencode.ai/inference/go/google/v1beta")
	o := parseOK(t, "--dir", t.TempDir())
	if !o.BaseNormalized {
		t.Fatal("把 google/v1beta 填进 base 时应被识别并还原")
	}
	if o.Endpoints.Google != "https://opencode.ai/inference/go/google/v1beta" {
		t.Fatalf("还原后 google = %q", o.Endpoints.Google)
	}
	if o.Endpoints.Chat != DefaultChat {
		t.Fatalf("还原后 chat = %q", o.Endpoints.Chat)
	}
}
