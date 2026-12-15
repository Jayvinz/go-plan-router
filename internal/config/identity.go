package config

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
)

// 客户端身份：出站请求在上游眼里"是谁"。
//
// 这个项目本身不是任何一家 coding agent，但上游普遍按"客户端指纹 + 会话头"
// 决定是否服务、怎么路由、缓存挂在哪。默认把自己装成 OpenCode，理由很实际：
// 那是这个代理诞生的原因，也是唯一被 opencode.ai 无条件接受的形状。
//
// 但伪装是有代价的：上游会把配额、风控、限流算在一个你并不拥有的客户端名下。
// 所以：
//   - 每个预设都能被 --client-ua / --client-header 覆盖；
//   - generic 模式只报自己的 UA；
//   - custom 模式完全由你自己写；
//   - 只对你有权访问的上游使用这些身份。
//
// 预设分两档可信度，文档里照实写：
//   - 有抓包/逆向依据的：opencode、claude-code、codex；
//   - 只有"客户端 token 被网关接受"这一条社区依据的：cursor / cline /
//     roo-code / kilo-code / pi / omp，以及 trae / qoder / codebuddy /
//     workbuddy / antigravity。后一批的版本号是占位，用 --client-ua 换成你
//     本机真实版本更稳。
const (
	IdentityOpenCode = "opencode"
	IdentityGeneric  = "generic"
	IdentityCustom   = "custom"
	IdentityAuto     = "auto"
)

// OpenCodeUA 是实测 OpenCode CLI 发往 opencode.ai 的 UA 形状：
//
//	opencode/<channel>/<version>/<client>
//
// 版本段会随客户端升级变化。写死一个版本号迟早显得可疑，所以默认填 latest，
// 真有上游挑版本时用 PROXY_CLIENT_UA 覆盖成当下真实值。
const OpenCodeUA = "opencode/latest/2.1.4/cli"

// Preset 是一个客户端身份的完整描述。
type Preset struct {
	// Name 是配置里写的名字。
	Name string
	// Label 是给人看的产品名。
	Label string
	// UA 是默认的 User-Agent。
	UA string
	// Headers 是这个客户端除 UA 之外的指纹头。
	Headers map[string]string
	// Verified 说明这份指纹是怎么来的，会原样出现在文档里。
	Verified string
}

// presets 是内置身份表。新增一个客户端只需要在这里加一行。
//
// 键一律用 http.CanonicalHeaderKey 的形式：Transport 写入时本来就会规范化，
// 这里保持同一种写法，免得 map 里一半小写一半首字母大写。
var presets = map[string]Preset{
	"opencode": {
		Name: "opencode", Label: "OpenCode CLI", UA: OpenCodeUA,
		Headers: map[string]string{
			// 有意不发 x-opencode-request：v1 用它区分请求类型，v2 网关对匿名
			// 请求带这个头会直接 403 —— 发了等于自找失败。
			// x-opencode-session-id 也不必发，真正起作用的是 x-opencode-session
			// （由会话模块按 provider 决定）。
			"X-Opencode-Client":  "cli",
			"X-Opencode-Project": "global",
		},
		Verified: "抓包实测（opencode 2.1.4 发往 opencode.ai）",
	},
	"claude-code": {
		Name: "claude-code", Label: "Claude Code", UA: "claude-cli/2.1.327 (external, cli)",
		Headers: map[string]string{
			"X-App": "cli",
			// 官方 CLI 每条请求都带这个头，声明"这是命令行而不是浏览器"。
			// 部分中转拿它做准入判断，缺了会被当成非原生客户端。
			"Anthropic-Dangerous-Direct-Browser-Access": "true",
		},
		Verified: "抓包与公开逆向记录（claude-cli/<ver> (external, cli) + x-app: cli）",
	},
	"codex": {
		Name: "codex", Label: "Codex CLI", UA: "codex_cli_rs/0.177.4",
		Headers: map[string]string{
			"Originator":  "codex_cli_rs",
			"Version":     "0.177.4",
			"OpenAI-Beta": "responses=experimental",
		},
		Verified: "官方客户端常量 + 抓包（originator 与 version 成对出现）",
	},
	"cursor":    {Name: "cursor", Label: "Cursor", UA: "Cursor/1.0.3", Verified: "社区实测网关接受的 token"},
	"cline":     {Name: "cline", Label: "Cline", UA: "Cline/3.0.74", Verified: "社区实测网关接受的 token"},
	"roo-code":  {Name: "roo-code", Label: "Roo Code", UA: "Roo-Code/3.0.0", Verified: "社区实测网关接受的 token"},
	"kilo-code": {Name: "kilo-code", Label: "Kilo Code", UA: "kilo-code/7.8.27", Verified: "社区实测网关接受的 token"},
	"pi":        {Name: "pi", Label: "Pi", UA: "pi/1.5.2 (darwin; node; arm64)", Verified: "社区实测网关接受的 token"},
	"omp":       {Name: "omp", Label: "omp", UA: "omp/18.22.2", Verified: "社区实测网关接受的 token"},

	"trae":        {Name: "trae", Label: "Trae", UA: "Trae/1.0.0", Verified: "客户端 token 已确认；版本号为占位"},
	"qoder":       {Name: "qoder", Label: "Qoder", UA: "Qoder/1.0.0", Verified: "客户端 token 已确认；版本号为占位"},
	"codebuddy":   {Name: "codebuddy", Label: "CodeBuddy", UA: "CodeBuddy/1.0.0", Verified: "客户端 token 已确认；版本号为占位"},
	"workbuddy":   {Name: "workbuddy", Label: "WorkBuddy", UA: "WorkBuddy/1.0.0", Verified: "客户端 token 已确认；版本号为占位"},
	"antigravity": {Name: "antigravity", Label: "反重力 / Antigravity", UA: "Antigravity/1.0.0", Verified: "客户端 token 已确认；版本号为占位"},
}

// presetAliases 是常见别名。用户嘴里说"反重力"、"cc"、"agy"，配置里不该报错。
var presetAliases = map[string]string{
	"claude":          "claude-code",
	"claudecli":       "claude-code",
	"claude_cli":      "claude-code",
	"cc":              "claude-code",
	"codex-cli":       "codex",
	"codex_cli":       "codex",
	"roo":             "roo-code",
	"roocode":         "roo-code",
	"kilo":            "kilo-code",
	"kilocode":        "kilo-code",
	"agy":             "antigravity",
	"antigravity-cli": "antigravity",
	"cb":              "codebuddy",
	"wb":              "workbuddy",
}

// Presets 返回按名字排序的预设表，给帮助文本与文档用。
func Presets() []Preset {
	out := make([]Preset, 0, len(presets))
	for _, p := range presets {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// PresetNames 返回所有可用的预设名（含三种特殊模式）。
func PresetNames() []string {
	out := make([]string, 0, len(presets)+3)
	for _, p := range Presets() {
		out = append(out, p.Name)
	}
	return append(out, IdentityGeneric, IdentityCustom, IdentityAuto)
}

// identityDenied 是绝不允许被"客户端身份"改写的头，附上原因（直接进错误信息）。
//
// 这些不是洁癖：Authorization 由服务端 key 池决定（让客户端覆盖等于把口令送到
// 上游、并绕过 key 淘汰）；Accept-Encoding 必须是 identity，否则 SSE 会被压成
// 一段一段到；Host / Content-Length 由 Transport 按实际连接算，写死只会 400。
var identityDenied = map[string]string{
	"authorization":       "上游 key 由服务端 key 池决定，客户端不能覆盖",
	"x-api-key":           "上游 key 由服务端 key 池决定，客户端不能覆盖",
	"api-key":             "上游 key 由服务端 key 池决定，客户端不能覆盖",
	"proxy-authorization": "代理凭据由 UPSTREAM_PROXY 决定",
	"host":                "Host 由实际连接目标决定",
	"content-length":      "Content-Length 由请求体长度决定",
	"transfer-encoding":   "分帧方式由 Transport 决定",
	"connection":          "连接管理由 Transport 决定",
	"accept-encoding":     "必须是 identity，否则流式响应会被压缩成一段一段到",
	"content-type":        "固定为 application/json",
	"accept":              "固定声明 SSE/JSON，改它会影响流式行为",
	"user-agent":          "请用 --client-ua / PROXY_CLIENT_UA 设置（值里可能带分号，放进列表会被切碎）",
}

// ParseIdentityHeaders 解析 "Name: Value" 列表，分隔符是换行或分号。
//
// 不支持把 User-Agent 写进这个列表：UA 值里常有 "; Win64)" 这种片段，按分号切
// 会把它切碎。UA 走专门的 --client-ua / PROXY_CLIENT_UA。
func ParseIdentityHeaders(raw string) (map[string]string, error) {
	out := map[string]string{}
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == '\n' || r == '\r' || r == ';'
	})
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, value, ok := strings.Cut(part, ":")
		if !ok {
			return nil, fmt.Errorf("身份头 %q 缺少冒号，应为 \"Name: Value\"", part)
		}
		name = strings.TrimSpace(name)
		value = strings.TrimSpace(value)
		if name == "" {
			return nil, fmt.Errorf("身份头 %q 没有名字", part)
		}
		canonical := http.CanonicalHeaderKey(name)
		if !validHeaderName(canonical) {
			return nil, fmt.Errorf("身份头名字 %q 含非法字符", name)
		}
		if reason, denied := identityDenied[strings.ToLower(canonical)]; denied {
			return nil, fmt.Errorf("不能把 %s 当作客户端身份头：%s", canonical, reason)
		}
		if value == "" {
			return nil, fmt.Errorf("身份头 %s 的值为空", canonical)
		}
		out[canonical] = value
	}
	return out, nil
}

// validHeaderName 按 RFC 7230 token 规则校验，避免把奇怪的东西塞进请求行。
func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-' || c == '_' || c == '.':
		default:
			return false
		}
	}
	return true
}

// LookupPreset 按名字（含别名）找预设。
func LookupPreset(mode string) (Preset, bool) {
	name := strings.ToLower(strings.TrimSpace(mode))
	if alias, ok := presetAliases[name]; ok {
		name = alias
	}
	p, ok := presets[name]
	return p, ok
}

// ResolveIdentity 把模式 + UA + 自定义头合成最终要发给上游的身份头。
//
// 优先级：自定义头 > 显式 UA > 预设自带的默认值。这样"只想换个 UA"和"想加一个
// 组织标识"都不用写全量配置。
func ResolveIdentity(mode, ua string, custom map[string]string, provider Provider) (map[string]string, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = IdentityOpenCode
	}
	if mode == IdentityAuto {
		if provider == ProviderOpenCode {
			mode = IdentityOpenCode
		} else {
			mode = IdentityGeneric
		}
	}
	switch mode {
	case IdentityGeneric, IdentityCustom:
		out := map[string]string{"User-Agent": UserAgent}
		if ua = strings.TrimSpace(ua); ua != "" {
			out["User-Agent"] = ua
		}
		for k, v := range custom {
			out[k] = v
		}
		return out, nil
	}

	preset, ok := LookupPreset(mode)
	if !ok {
		return nil, fmt.Errorf("PROXY_CLIENT_IDENTITY=%q 不是已知的客户端身份 (可用: %s)",
			mode, strings.Join(PresetNames(), ", "))
	}
	out := map[string]string{"User-Agent": preset.UA}
	for k, v := range preset.Headers {
		out[k] = v
	}
	if ua = strings.TrimSpace(ua); ua != "" {
		out["User-Agent"] = ua
	}
	for k, v := range custom {
		out[k] = v
	}
	return out, nil
}

// IdentityLabel 是给人看的身份描述，进启动横幅：认得出"现在装成谁"。
func IdentityLabel(mode string) string {
	if p, ok := LookupPreset(mode); ok {
		return p.Label + " · " + p.UA
	}
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case IdentityGeneric:
		return "本程序自己 · " + UserAgent
	case IdentityCustom:
		return "完全自定义"
	case IdentityAuto, "":
		return "跟随上游类型"
	}
	return mode
}
