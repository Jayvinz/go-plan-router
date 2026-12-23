package config

import (
	"net/url"
	"strings"
)

// 默认上游。OpenCode Go 网关的四套协议不在同一层：
// chat/responses 在 openai/v1 下，messages 在 anthropic/v1 下，
// Google 原生协议在 google/v1beta 下，模型目录在 v1 下。
const (
	DefaultBase   = "https://opencode.ai/inference/go"
	DefaultChat   = "https://opencode.ai/inference/go/openai/v1/chat/completions"
	DefaultGoogle = "https://opencode.ai/inference/go/google/v1beta"
	DefaultModel  = "https://opencode.ai/inference/go/v1/models"
)

// Provider 决定路径拼接模板，以及会话头怎么发（名字与开关）。
type Provider string

const (
	ProviderOpenCode    Provider = "opencode"
	ProviderCommandCode Provider = "commandcode"
	ProviderGeneric     Provider = "generic"
)

// Endpoints 是五个落点。各套地址各自独立，不做协议互转。
//
// Google 存的是 v1beta 根地址（不是完整叶子）：模型与方法在路径里动态拼接，
// 例如 <Google>/models/{model}:generateContent、<Google>/interactions。
type Endpoints struct {
	Chat      string
	Responses string
	Messages  string
	Google    string
	Models    string
}

var endpointTemplates = map[Provider]map[string]string{
	ProviderOpenCode: {
		"chat":      "/openai/v1/chat/completions",
		"responses": "/openai/v1/responses",
		"messages":  "/anthropic/v1/messages",
		"google":    "/google/v1beta",
		"models":    "/v1/models",
	},
	// Command Code 的 Provider API 路径与 generic 相同（base 写到
	// /provider/v1），区别只在会话头，所以不单独建模板，由 EndpointsFromBase
	// 回落到 generic。
	ProviderGeneric: {
		"chat":      "/chat/completions",
		"responses": "/responses",
		"messages":  "/messages",
		"google":    "/v1beta",
		"models":    "/models",
	},
}

// defaultSessionHeader 返回 provider 约定的会话头名与默认发不发。
//
// OpenCode 用 x-opencode-session 命名缓存前缀；Command Code Provider API
// （/v1/chat/completions、/v1/responses、/v1/messages）用
// CommandCode-Session-Id，自 2026-12-23 23:59 UTC 起缺它直接 400
// session_id_required。generic 默认不发，但显式 --session-header 仍沿用老行为
// 发 x-opencode-session。
func defaultSessionHeader(p Provider) (string, bool) {
	switch p {
	case ProviderCommandCode:
		return "CommandCode-Session-Id", true
	case ProviderOpenCode:
		return "x-opencode-session", true
	}
	return "x-opencode-session", false
}

// NormalizeBase 在用户误把完整 chat 地址填进 UPSTREAM_BASE_URL 时还原成 base。
//
// 老用户照着旧变量名复制过来是常见误操作，静默拼出
// .../v1/chat/completions/chat/completions 很难排查。
func NormalizeBase(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return strings.TrimSpace(raw), false
	}
	path := strings.TrimRight(u.Path, "/")
	changed := false
	for _, suffix := range []string{"/openai/v1/chat/completions", "/chat/completions", "/completions", "/google/v1beta"} {
		if strings.HasSuffix(path, suffix) {
			path = path[:len(path)-len(suffix)]
			changed = true
			break
		}
	}
	// OpenCode 完整地址剥掉叶子后还剩 openai/v1，那层属于端点模板，
	// 不剥会在拼接时重复一次。
	if strings.HasSuffix(path, "/openai/v1") {
		path = path[:len(path)-len("/openai/v1")]
		changed = true
	}
	out := *u
	out.Path = strings.TrimRight(path, "/")
	out.RawQuery = ""
	out.Fragment = ""
	out.RawPath = ""
	return out.String(), changed
}

// EndpointsFromBase 按 provider 模板从 base 拼出五个端点。
func EndpointsFromBase(base string, p Provider) Endpoints {
	tpl, ok := endpointTemplates[p]
	if !ok {
		tpl = endpointTemplates[ProviderGeneric]
	}
	root := strings.TrimRight(base, "/")
	google := root + tpl["google"]
	if p == ProviderGeneric || !ok {
		// 通用 base 通常已经写到版本段（如 /v1 或 /v1beta）：把 /v1 换成
		// /v1beta，已经是 /v1beta 就原样用，否则补上 /v1beta。
		if strings.HasSuffix(root, "/v1beta") {
			google = root
		} else if strings.HasSuffix(root, "/v1") {
			google = strings.TrimSuffix(root, "/v1") + "/v1beta"
		} else {
			google = root + "/v1beta"
		}
	}
	return Endpoints{
		Chat:      root + tpl["chat"],
		Responses: root + tpl["responses"],
		Messages:  root + tpl["messages"],
		Google:    google,
		Models:    root + tpl["models"],
	}
}

func replaceEndpointLeaf(raw, leaf string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	path := strings.TrimRight(u.Path, "/")
	cut := 0
	for _, suffix := range []string{"/chat/completions", "/completions"} {
		if strings.HasSuffix(path, suffix) {
			cut = len(suffix)
			break
		}
	}
	if cut > 0 {
		path = path[:len(path)-cut] + "/" + leaf
	} else if head, last := splitLastSegment(path); last != "" {
		path = head + "/" + leaf
	} else {
		path = path + "/" + leaf
	}
	out := *u
	out.Path = path
	out.RawPath = ""
	return out.String()
}

func splitLastSegment(path string) (string, string) {
	i := strings.LastIndex(path, "/")
	if i < 0 {
		return "", path
	}
	return path[:i], path[i+1:]
}

// SiblingURL 把 chat 端点换成同级的响应端点。
//
// chat 端点的形状是 <prefix>/chat/completions，响应端点是 <prefix>/responses
// —— 注意少了 chat 这一段，所以“只换最后一个叶子”会得到 /v1/chat/responses
// 这种不存在的路径。先按已知后缀整体替换，认不出来才退回换叶子，这样老变量
// 里的自定义完整地址也不会失效。
func SiblingURL(raw, leaf string) string {
	return replaceEndpointLeaf(raw, leaf)
}

// MessagesURL 把 chat 端点换成 Anthropic messages 端点。
//
// chat 是 <prefix>/openai/v1/chat/completions，messages 是
// <prefix>/anthropic/v1/messages —— 两处都变：provider 段 openai ->
// anthropic，叶子 chat/completions -> messages。只换叶子会得到
// .../openai/v1/messages，上游 404。
func MessagesURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	path := strings.TrimRight(u.Path, "/")
	for _, suffix := range []string{"/chat/completions", "/completions", "/messages"} {
		if strings.HasSuffix(path, suffix) {
			path = path[:len(path)-len(suffix)]
			break
		}
	}
	segs := strings.Split(path, "/")
	for i := len(segs) - 1; i >= 0; i-- {
		if segs[i] == "openai" {
			segs[i] = "anthropic"
			break
		}
	}
	path = strings.TrimRight(strings.Join(segs, "/"), "/") + "/messages"
	out := *u
	out.Path = path
	out.RawPath = ""
	return out.String()
}

// GoogleURL 从 chat 端点推出 Google 原生 v1beta 的根地址。
//
// OpenCode 的形状是 <prefix>/openai/v1/chat/completions，对应
// <prefix>/google/v1beta；通用服务商则是 <prefix>/v1/chat/completions ->
// <prefix>/v1beta。只换叶子会得到 .../openai/v1beta，上游 404。
func GoogleURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	path := strings.TrimRight(u.Path, "/")
	cut := 0
	for _, suffix := range []string{"/chat/completions", "/completions"} {
		if strings.HasSuffix(path, suffix) {
			cut = len(suffix)
			break
		}
	}
	if cut > 0 {
		path = path[:len(path)-cut]
	}
	segs := strings.Split(path, "/")
	swapped := false
	for i := len(segs) - 1; i >= 0; i-- {
		if segs[i] == "openai" {
			segs[i] = "google"
			swapped = true
			break
		}
	}
	path = strings.TrimRight(strings.Join(segs, "/"), "/")
	switch {
	case swapped && strings.HasSuffix(path, "/v1"):
		path = strings.TrimSuffix(path, "/v1") + "/v1beta"
	case swapped:
		if !strings.HasSuffix(path, "/v1beta") {
			path += "/v1beta"
		}
	case strings.HasSuffix(path, "/v1"):
		path = strings.TrimSuffix(path, "/v1") + "/v1beta"
	case strings.HasSuffix(path, "/v1beta"):
	default:
		path += "/v1beta"
	}
	out := *u
	out.Path = path
	out.RawPath = ""
	out.RawQuery = ""
	out.Fragment = ""
	return out.String()
}

// ModelsURL 从 chat 端点推出同主机的模型目录端点。
//
// 通用 OpenAI 兼容服务的规律是 <prefix>/v1/chat/completions ->
// <prefix>/v1/models。OpenCode 自己那套目录少一层 openai，那是它独有的结构，
// 所以只在完全没改地址时才用写死的默认值。
func ModelsURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	path := strings.TrimRight(u.Path, "/")
	cut := 0
	for _, suffix := range []string{"/chat/completions", "/completions"} {
		if strings.HasSuffix(path, suffix) {
			cut = len(suffix)
			break
		}
	}
	if cut > 0 {
		path = path[:len(path)-cut]
	}
	path += "/models"
	out := *u
	out.Path = path
	out.RawPath = ""
	return out.String()
}

// ResolveProvider 在 auto 时按上游地址推断，否则返回显式值。
//
// 判断只看 host（和老网关的 /inference/go/ 路径特征），不看 key 的形状 ——
// 自搭的网关可能用任何形式的 key，用它猜会猜错。老用户只设了
// OPENCODE_UPSTREAM 指向自搭地址时按 OpenCode 处理，这样升级不改行为。
func ResolveProvider(upstreamURL, configured string, legacy bool) Provider {
	switch strings.ToLower(strings.TrimSpace(configured)) {
	case "opencode":
		return ProviderOpenCode
	case "commandcode":
		return ProviderCommandCode
	case "generic":
		return ProviderGeneric
	}
	if legacy {
		return ProviderOpenCode
	}
	u, err := url.Parse(upstreamURL)
	if err != nil {
		return ProviderGeneric
	}
	host := strings.ToLower(u.Hostname())
	if host == "opencode.ai" || strings.HasSuffix(host, ".opencode.ai") {
		return ProviderOpenCode
	}
	// base 通常写到 /inference/go 就没有尾斜杠了，完整 chat 地址则是
	// /inference/go/openai/v1/chat/completions —— 两种都要认出来。
	if strings.Contains(u.Path, "/inference/go/") ||
		strings.HasSuffix(strings.TrimRight(u.Path, "/"), "/inference/go") {
		return ProviderOpenCode
	}
	// Command Code Provider API: https://api.commandcode.ai/provider/v1。
	// 只认域名 —— /provider/v1 这种路径不是它独有的，按路径猜会误判。
	if host == "commandcode.ai" || strings.HasSuffix(host, ".commandcode.ai") {
		return ProviderCommandCode
	}
	return ProviderGeneric
}

// HostKey 把 URL 规范化成 (host, port)，用来判断两个端点是不是同一台机器。
//
// 只比 hostname 是不够的：写 https://h 和 http://h 时 port 都是空，会被判成
// 同一台机器而共用连接池 —— 但那个池的 TLS 标志来自第一个端点的 scheme。
func HostKey(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return strings.ToLower(u.Hostname()) + ":" + port
}
