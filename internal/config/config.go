package config

import (
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultPort 刻意避开常见范围。8000 / 8080 / 8787 / 3000 这些是各类开发
	// 工具的重灾区，撞上之后报的是 "address already in use"，而用户很难想到
	// 是别的软件占着。45104 落在注册端口的冷门区间（也避开 49152+ 的临时
	// 端口段，那里是系统随机分配的，更容易被抢），实测可绑定。
	DefaultPort = 45104
	DefaultHost = "127.0.0.1"

	// Version 是程序版本，同时写进 .instance.json、/health 与启动横幅。
	//
	// v1.0.0 是 Go 重写后的第一个正式版本；v1.1.0 增加上游
	// HTTP/2 多路复用、HTTP/3 (QUIC) 开关与 HTTP/2 探活/写超时；v1.2.0 增加
	// Google Gemini 原生 v1beta 接口原样转发；v1.3.0 增加 Command Code
	// Provider API 支持（CommandCode-Session-Id 会话头）与 HTTP/2 大请求分流
	// （达阈值改走独立 HTTP/1.1 连接池）；v1.4.0 是按全仓审计结果做的稳定性
	// 与统计正确性修复（流式 usage 合并、透明接口坏 key 淘汰、会话覆盖值校验、
	// 建连总超时预算、响应头白名单透传等）；v1.4.1 修复陈旧实例锁在重启后
	// PID 被别的程序复用时误判“已有实例在运行”导致服务起不来，并随仓库更名
	// go-plan-router 更新文档（英文为默认，中文移到 .zh-CN.md）；v1.5.0 全仓
	// 更名为 go-plan-router（模块路径、命令目录、二进制名、/health 标识、
	// UserAgent 与自启标签），并兼容迁移旧版自启项与旧实例端口识别。Go 重写期间
	// 内部用过 6.0.0（承接 Python 版的 5.x），从未对外发布；对外版本线是
	// v0.1.0（Python 时代）→ v1.0.0 → v1.1.0 → v1.2.0 → v1.3.0 → v1.4.0 → v1.4.1 → v1.5.0，不该出现断层。
	Version = "1.5.0"
	// AppName 是程序标识：写进 /health 的 app 字段，端口探查靠它识别
	// "这是本程序的实例"（配了口令后匿名 /health 只回 ok+app）。
	AppName = "go-plan-router"
	// UserAgent 是 identity=generic 时打给上游的 UA。
	UserAgent = "go-plan-router/1.5"
)

// ProxyConfig 描述上游网络代理（只影响打给上游的流量，不影响本机监听）。
type ProxyConfig struct {
	Scheme   string
	Host     string
	Port     int
	User     string
	Password string
	IsSOCKS  bool
	Enabled  bool
}

// parseProxyConfig 解析 http/https/socks5/socks5h 形式的上游代理，并返回
// 解析告警。
//
// 支持的协议：http/https 走 CONNECT（https 会先与代理做 TLS 握手）；socks5/
// socks5h 走内置握手，域名交给代理解析（这样代理后面的服务可以只有内网名）。
// 凭据写在 URL 里。不认识的协议或非法端口一律告警并按未配置处理，避免用户
// 以为配了代理、实际连错协议或静默回落默认端口。
func parseProxyConfig(raw string, enabled bool) (ProxyConfig, string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ProxyConfig{}, ""
	}
	candidate := raw
	// 少写 http:// 很常见。裸 "localhost:7890" 会被 url.Parse 解析成
	// Scheme=localhost、Host=""，于是代理静默变成"未配置"，弱网下所有请求
	// 都超时还看不出原因 —— 没写 scheme 时按 http 补全。
	if !strings.Contains(candidate, "://") {
		candidate = "http://" + candidate
	}
	u, err := url.Parse(candidate)
	if err != nil || u.Hostname() == "" {
		return ProxyConfig{}, fmt.Sprintf(
			"UPSTREAM_PROXY / --upstream-proxy = %q 无法解析 (应为 http://host:port 或 socks5://host:port), 按未配置处理",
			raw)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "" {
		scheme = "http"
	}
	switch scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return ProxyConfig{}, fmt.Sprintf(
			"UPSTREAM_PROXY / --upstream-proxy = %q 的协议 %q 不支持 (仅支持 http/https/socks5/socks5h), 按未配置处理",
			raw, scheme)
	}
	p := ProxyConfig{Scheme: scheme, Host: u.Hostname()}
	defPort := 80
	switch scheme {
	case "https":
		defPort = 443
	case "socks5", "socks5h":
		defPort = 1080
		p.IsSOCKS = true
	}
	p.Port = defPort
	if ps := u.Port(); ps != "" {
		n, err := strconv.Atoi(ps)
		if err != nil || n < 1 || n > 65535 {
			return ProxyConfig{}, fmt.Sprintf(
				"UPSTREAM_PROXY / --upstream-proxy = %q 的端口 %q 无效 (应为 1~65535), 按未配置处理",
				raw, ps)
		}
		p.Port = n
	}
	if u.User != nil {
		p.User = u.User.Username()
		p.Password, _ = u.User.Password()
	}
	p.Enabled = enabled && p.Host != ""
	return p, ""
}

// Label 给启动横幅用。密码永远不进这个字符串。
func (p ProxyConfig) Label() string {
	if p.Host == "" {
		return "未配置"
	}
	shown := fmt.Sprintf("%s://%s:%d", p.Scheme, p.Host, p.Port)
	if !p.Enabled {
		return shown + " (已禁用)"
	}
	return shown
}

// AuthHeader 返回 Proxy-Authorization 的值；没有凭据时返回空串。
func (p ProxyConfig) AuthHeader() string {
	if p.User == "" && p.Password == "" {
		return ""
	}
	token := base64.StdEncoding.EncodeToString([]byte(p.User + ":" + p.Password))
	return "Basic " + token
}

// Options 是进程级配置。命令行 > 通用环境变量 > 老环境变量 > 默认。
type Options struct {
	Dir  string // 实例目录：.env / metrics.db / .instance.json 都在这里
	Name string // 实例名，面板与横幅上显示，用来区分同时运行的多个实例

	Host         string
	Port         int
	AutoPort     bool
	AutoPortSpan int
	Force        bool

	DBPath      string
	SessionMode string
	MaxSessions int
	Strip       bool
	SyncModels  bool

	KeyMode   string
	KeysRaw   string
	SingleKey string
	// AccessKeys 是下游调用 /v1/* 用的访问口令。
	// AdminKeys 是面板 /api/* 的管理口令；不设时沿用 AccessKeys（兼容老部署），
	// 但公网部署应分开，避免拿到 API 口令的人能看面板、改 key 状态。
	AccessKeys []string
	AdminKeys  []string
	// MaxBodyBytes 是单个请求体上限（防超大请求把内存打满），0 = 用默认值。
	MaxBodyBytes int64
	// RetentionDays 是请求明细保留天数；0 表示永不清理。默认 90 天：
	// requests 表只增不减，一年上百万行会让面板每秒聚合和导出越来越慢。
	RetentionDays int

	LogMode     string // prod | debug
	LogFile     string
	LogMaxBytes int64
	LogBackups  int

	Provider Provider
	// SessionHeaderName 是当前 provider 的会话头名：opencode 是
	// x-opencode-session，commandcode 是 CommandCode-Session-Id。
	SessionHeaderName string
	SendSessionHeader bool
	// 客户端身份：上游眼里"这个请求是谁发的"。默认伪装成 OpenCode CLI，
	// 可用 --client-identity generic 关掉，或用 --client-ua / --client-header
	// 任意覆盖。ClientHeaders 是最终结果（含 User-Agent），server 直接照它拼。
	ClientIdentity string
	ClientUA       string
	ClientHeaders  map[string]string
	Base           string
	BaseNormalized bool
	Endpoints      Endpoints

	Proxy            ProxyConfig
	TimeoutConnect   time.Duration
	TimeoutTTFT      time.Duration
	TimeoutIdle      time.Duration
	PoolIdle         time.Duration
	PoolMaxIdle      int
	TCPKeepAlive     bool
	BreakerThreshold int
	BreakerOpen      time.Duration
	ConnRetries      int
	// HTTP2 控制上游连接是否协商 HTTP/2（多路复用）。默认关闭：HTTP/1.1
	// 一条连接一个请求，配合连接池；开启后同一上游的并发请求共享一条 TLS
	// 连接。详见 docs/reference.md「HTTP/2」一节。
	HTTP2 bool
	// HTTP2Ping 是 HTTP/2 连接空闲多久没收到任何帧就发一个 PING 探活，
	// 0 表示关闭。只对 HTTP/2 生效；需要 HTTP2 同时打开。
	HTTP2Ping time.Duration
	// HTTP2PingTimeout 是 PING 发出后等待 ACK 的超时，超时则关闭该连接
	// （0 按 Go 默认 15s）。只对 HTTP/2 生效。
	HTTP2PingTimeout time.Duration
	// HTTP2WriteTimeout 是 HTTP/2 连接写数据毫无进展时的超时，超时则关闭
	// 该连接；0 表示关闭（写阻塞无上界）。只对 HTTP/2 生效。
	HTTP2WriteTimeout time.Duration
	// HTTP2LargeBytes 是 HTTP/2 开启时“大请求走独立 HTTP/1.1 连接”的体积
	// 阈值（字节，默认 3.5MB）：请求体达到该值（含图片的请求同样按整体字节数
	// 判断）改走一条独立的 HTTP/1.1 连接池，不与其他流共享 h2 连接，避免大
	// 上传的 TCP 队头阻塞 / 连接级流控窗口拖慢同一条 h2 连接上的其他请求。
	// 0 表示关闭体积分流（所有请求都留在 h2）。只对 HTTP/2 生效，详见
	// docs/reference.md。
	HTTP2LargeBytes int64
	// HTTP3 控制上游连接是否改用 HTTP/3（QUIC）。QUIC 走 UDP，只能直连且
	// 上游端点必须是 https://：同时启用了上游代理（HTTP CONNECT / SOCKS5 只
	// 搬 TCP）或端点含 http:// 时，Parse 会告警并忽略 HTTP3；HTTP3 生效时
	// 忽略 HTTP2 设置。详见 docs/reference.md「HTTP/3（QUIC，默认关闭，仅直连）」。
	HTTP3    bool
	Warnings []string
}

// Debug 是日志等级的便捷判断。
func (o *Options) Debug() bool { return o.LogMode == "debug" }

// Loopback 判断监听地址是不是只对本机开放。
func (o *Options) Loopback() bool {
	switch o.Host {
	case "127.0.0.1", "localhost", "::1", "[::1]":
		return true
	}
	return false
}

// InstanceFile 是实例登记文件的名字（放在实例目录下）。
const InstanceFile = ".instance.json"

func envFloat(warn *[]string, name string, def float64) float64 {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		*warn = append(*warn, fmt.Sprintf("%s=%q 不是数字, 忽略 (用默认 %g)", name, raw, def))
		return def
	}
	return v
}

func envInt(warn *[]string, name string, def int) int {
	return int(envFloat(warn, name, float64(def)))
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

// prescanDir 在正式解析之前先找出 --dir，因为 .env 必须从实例目录读，
// 而 .env 里的值又要作为其余 flag 的默认值。
func prescanDir(args []string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		for _, name := range []string{"--dir", "-dir"} {
			if a == name && i+1 < len(args) {
				return args[i+1]
			}
			if strings.HasPrefix(a, name+"=") {
				return strings.TrimPrefix(a, name+"=")
			}
		}
	}
	return ""
}

// PrescanDir 在正式解析之前找出 --dir。main 需要在 Parse 之前就知道实例
// 目录，.env 得从那里读 —— 而 .env 里的值又要当其余 flag 的默认值。
func PrescanDir(args []string) string {
	return absDir(firstNonEmpty(prescanDir(args), os.Getenv("PROXY_DIR")))
}

func absDir(dir string) string {
	if dir == "" {
		if cwd, err := os.Getwd(); err == nil {
			return cwd
		}
		return "."
	}
	if abs, err := filepath.Abs(dir); err == nil {
		return abs
	}
	return dir
}

// Parse 解析配置。dotenv 已经先读过了（见 LoadDotEnv）。
func Parse(args []string) (*Options, error) {
	warn := []string{}
	dir := PrescanDir(args)

	o := &Options{
		Dir:           dir,
		Host:          firstNonEmpty(os.Getenv("HOST"), DefaultHost),
		Port:          envInt(&warn, "PORT", DefaultPort),
		AutoPort:      IsTruthy(os.Getenv("PROXY_AUTO_PORT")),
		AutoPortSpan:  envInt(&warn, "PROXY_AUTO_PORT_SPAN", 20),
		SessionMode:   firstNonEmpty(os.Getenv("PROXY_SESSION_MODE"), "conv"),
		MaxSessions:   1024,
		Strip:         true,
		SyncModels:    true,
		KeyMode:       firstNonEmpty(EnvFirst("UPSTREAM_KEY_MODE", "OPENCODE_KEY_MODE"), "serial"),
		KeysRaw:       EnvFirst("UPSTREAM_API_KEYS", "OPENCODE_API_KEYS"),
		SingleKey:     EnvFirst("UPSTREAM_API_KEY", "OPENCODE_API_KEY"),
		AdminKeys:     splitKeyList(os.Getenv("PROXY_ADMIN_KEYS")),
		MaxBodyBytes:  int64(envFloat(&warn, "PROXY_MAX_REQUEST_MB", 64) * (1 << 20)),
		RetentionDays: envInt(&warn, "PROXY_RETENTION_DAYS", 90),
		LogMode:       firstNonEmpty(os.Getenv("PROXY_LOG_MODE"), "prod"),
		LogFile:       os.Getenv("PROXY_LOG"),
		LogMaxBytes:   int64(envFloat(&warn, "PROXY_LOG_MAX_MB", 8.0) * (1 << 20)),
		LogBackups:    envInt(&warn, "PROXY_LOG_BACKUPS", 3),
		DBPath:        os.Getenv("METRICS_DB"),
		Name:          firstNonEmpty(os.Getenv("PROXY_NAME"), os.Getenv("PROXY_INSTANCE_NAME")),

		TimeoutConnect:    secs(envFloat(&warn, "UPSTREAM_TIMEOUT_CONNECT", 15)),
		TimeoutTTFT:       secs(envFloat(&warn, "UPSTREAM_TIMEOUT_TTFT", 65)),
		TimeoutIdle:       secs(envFloat(&warn, "UPSTREAM_TIMEOUT_IDLE", 35)),
		PoolIdle:          secs(envFloat(&warn, "UPSTREAM_POOL_IDLE_SECONDS", 90)),
		PoolMaxIdle:       envInt(&warn, "UPSTREAM_POOL_MAX_IDLE", 64),
		TCPKeepAlive:      !IsFalsy(os.Getenv("UPSTREAM_TCP_KEEPALIVE")),
		BreakerThreshold:  envInt(&warn, "UPSTREAM_BREAKER_THRESHOLD", 5),
		BreakerOpen:       secs(envFloat(&warn, "UPSTREAM_BREAKER_OPEN_SECONDS", 15)),
		ConnRetries:       envInt(&warn, "UPSTREAM_CONN_RETRIES", 2),
		HTTP2:             IsTruthy(os.Getenv("UPSTREAM_HTTP2")),
		HTTP2Ping:         secs(envFloat(&warn, "UPSTREAM_HTTP2_PING_SECONDS", 0)),
		HTTP2PingTimeout:  secs(envFloat(&warn, "UPSTREAM_HTTP2_PING_TIMEOUT_SECONDS", 15)),
		HTTP2WriteTimeout: secs(envFloat(&warn, "UPSTREAM_HTTP2_WRITE_TIMEOUT_SECONDS", 0)),
		HTTP2LargeBytes:   int64(envFloat(&warn, "UPSTREAM_HTTP2_LARGE_MB", 3.5) * (1 << 20)),
		HTTP3:             IsTruthy(os.Getenv("UPSTREAM_HTTP3")),
	}
	proxyCfg, proxyWarn := parseProxyConfig(EnvFirst("UPSTREAM_PROXY"),
		!IsFalsy(os.Getenv("UPSTREAM_PROXY_ENABLED")))
	if proxyWarn != "" {
		warn = append(warn, proxyWarn)
	}
	o.Proxy = proxyCfg
	o.Warnings = warn

	fs := flag.NewFlagSet("go-plan-router", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var (
		apiKeys       stringList
		accessKeys    stringList
		adminKeys     stringList
		clientHeaders stringList
	)
	fs.StringVar(&o.Dir, "dir", o.Dir, "实例目录: .env / metrics.db / .instance.json 的所在 (默认当前目录)")
	fs.StringVar(&o.Name, "name", o.Name, "实例名, 面板与横幅上显示 (默认目录名), 用于区分同时运行的多个实例")
	fs.StringVar(&o.Host, "host", o.Host, "监听地址: 127.0.0.1 只允许本机 (默认); 0.0.0.0 或具体网卡 IP 允许外部访问 —— 此时必须配置访问口令")
	fs.IntVar(&o.Port, "port", o.Port, fmt.Sprintf("监听端口 (默认 %d, 也可用 PORT 环境变量)", DefaultPort))
	fs.BoolVar(&o.AutoPort, "auto-port", o.AutoPort, "端口被占用时自动向上找一个空闲端口 (实际端口会写进 .instance.json 并打到横幅)")
	fs.IntVar(&o.AutoPortSpan, "auto-port-span", o.AutoPortSpan, "自动找端口时最多向上尝试几个")
	fs.BoolVar(&o.Force, "force", false, "忽略同目录已有实例的检查, 强行启动")
	fs.StringVar(&o.DBPath, "db", o.DBPath, "指标库路径 (默认 <dir>/metrics.db)")
	fs.StringVar(&o.SessionMode, "session-mode", o.SessionMode,
		"缓存命名空间的定键方式: conv=按客户端 X-Conversation-ID (默认); prefix=按消息指纹最长前缀; first-user=按前三条消息; off=每次新键")
	fs.IntVar(&o.MaxSessions, "max-sessions", o.MaxSessions, "会话指纹表容量上限")
	fs.Bool("no-strip", false, "不做时间类易变文本归一化")
	fs.Bool("no-sync", false, "启动时不拉模型目录")
	fs.Var(&apiKeys, "api-keys", "服务端上游 key, 可重复; 支持 LABEL=KEY[|WEIGHT] (|WEIGHT 为 balance 权重, |0=停用; 覆盖 UPSTREAM_API_KEYS)")
	fs.StringVar(&o.KeyMode, "key-mode", o.KeyMode, "多 key 模式: serial=用完一个换下一个 (默认); balance=按会话粘性 + 权重分摊")
	fs.String("upstream-provider", "", "上游提供商类型: auto (默认) / opencode / commandcode / generic")
	fs.Bool("session-header", false, "强制向上游发送会话头 (opencode: x-opencode-session; commandcode: CommandCode-Session-Id)")
	fs.Bool("no-session-header", false, "强制不发送会话头")
	fs.String("client-identity", "",
		"上游看到的客户端身份: "+strings.Join(PresetNames(), " / ")+
			" (默认 opencode; generic=只报自己的 UA; custom=完全自定义; auto=跟随上游类型)")
	fs.String("client-ua", "", "覆盖上游看到的 User-Agent (默认跟着身份模式走)")
	fs.Var(&clientHeaders, "client-header", "额外的客户端身份头, 形如 \"x-org: acme\", 可重复; 也支持 PROXY_CLIENT_HEADERS")
	fs.String("upstream-proxy", "", "上游网络代理: http://host:port 或 socks5://host:port (覆盖 UPSTREAM_PROXY)")
	fs.Bool("no-upstream-proxy", false, "禁用上游代理")
	fs.Float64("timeout-connect", o.TimeoutConnect.Seconds(), "上游建连超时 (秒): DNS + TCP + 代理握手 + TLS")
	fs.Float64("timeout-ttft", o.TimeoutTTFT.Seconds(), "发出请求到收到响应头的超时 (秒)")
	fs.Float64("timeout-idle", o.TimeoutIdle.Seconds(), "流式响应两个 chunk 之间的最大间隔 (秒)")
	fs.Float64("pool-idle", o.PoolIdle.Seconds(), "空闲连接回收时间 (秒)")
	fs.Bool("no-keepalive", false, "关闭上游连接的 TCP keepalive")
	fs.Int("breaker-threshold", o.BreakerThreshold, "连续失败多少次后熔断上游 (0 表示关闭)")
	fs.Float64("breaker-open", o.BreakerOpen.Seconds(), "熔断后快速失败持续秒数")
	fs.Int("conn-retries", o.ConnRetries, "建连阶段失败（请求未发出）时的重试次数, 0 表示不重试")
	fs.Bool("http2", o.HTTP2, "上游连接启用 HTTP/2 多路复用 (默认关; 开启后同一上游的并发请求共享一条 TLS 连接)")
	fs.Float64("http2-ping", o.HTTP2Ping.Seconds(), "HTTP/2 连接空闲多少秒后发 PING 探活 (0 = 关闭; 仅 --http2 生效)")
	fs.Float64("http2-ping-timeout", o.HTTP2PingTimeout.Seconds(), "HTTP/2 PING 等待 ACK 的超时秒数 (默认 15; 超时关闭该连接)")
	fs.Float64("http2-write-timeout", o.HTTP2WriteTimeout.Seconds(), "HTTP/2 连接写数据无进展的超时秒数 (0 = 关闭; 仅 --http2 生效)")
	fs.Float64("http2-large-mb", float64(o.HTTP2LargeBytes)/(1<<20), "请求体达到该 MB 的请求改走独立 HTTP/1.1 连接 (默认 3.5; 0 = 关闭体积分流; 仅 --http2 生效)")
	fs.Bool("http3", o.HTTP3, "上游连接改用 HTTP/3 (QUIC; 仅直连可用, 配置了上游代理时会被忽略; 生效时忽略 --http2)")
	fs.Var(&accessKeys, "access-key", "启用下游访问鉴权, 客户端需带 Authorization: Bearer KEY; 可重复")
	fs.Var(&adminKeys, "admin-key", "面板 /api/* 的管理口令 (建议与下游口令分开); 可重复")
	fs.Bool("public", false, "显式关闭下游访问鉴权 (覆盖 PROXY_ACCESS_KEYS)")
	fs.Float64("max-request-mb", float64(o.MaxBodyBytes)/(1<<20), "单个请求体上限 MB (默认 64)")
	fs.IntVar(&o.RetentionDays, "retention-days", o.RetentionDays,
		"请求明细保留天数 (默认 90, 0 表示永不清理)")
	fs.StringVar(&o.LogMode, "log-mode", o.LogMode, "日志详细程度: prod 只留精炼结论 (默认); debug 加逐阶段耗时")
	fs.Bool("debug", false, "等同 --log-mode debug")
	fs.StringVar(&o.LogFile, "log-file", o.LogFile, "日志落盘路径 (默认不落盘, 只输出到控制台)")
	fs.Float64("log-max-mb", float64(o.LogMaxBytes)/(1<<20), "单个日志文件大小上限 MB (0 表示不限)")
	fs.IntVar(&o.LogBackups, "log-backups", o.LogBackups, "轮转保留份数 (0 表示不保留直接清空)")
	fs.Bool("version", false, "打印版本后退出")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if rest := fs.Args(); len(rest) > 0 {
		return nil, fmt.Errorf("无法识别的参数: %s", strings.Join(rest, " "))
	}

	// 目录与名称：--dir 可能被改过，重新归一。名称默认取目录名，这样两个
	// 目录下的实例在面板上天然能区分开。
	o.Dir = absDir(o.Dir)
	if o.Name == "" || o.Name == "." {
		o.Name = filepath.Base(o.Dir)
	}

	if fs.Lookup("version").Value.String() == "true" {
		return o, ErrVersionRequested
	}

	// --debug 是 --log-mode debug 的简写，保留兼容性。
	if boolFlag(fs, "debug") {
		o.LogMode = "debug"
	}
	o.Strip = !boolFlag(fs, "no-strip")
	o.SyncModels = !boolFlag(fs, "no-sync")
	if boolFlag(fs, "public") {
		o.AccessKeys = nil
	} else if len(accessKeys) > 0 {
		o.AccessKeys = splitKeyList(strings.Join(accessKeys, ","))
	} else {
		o.AccessKeys = splitKeyList(os.Getenv("PROXY_ACCESS_KEYS"))
	}
	if len(adminKeys) > 0 {
		o.AdminKeys = splitKeyList(strings.Join(adminKeys, ","))
	} else {
		o.AdminKeys = splitKeyList(os.Getenv("PROXY_ADMIN_KEYS"))
	}
	mb := floatFlag(fs, "max-request-mb")
	if mb < 1 {
		mb = 1
	}
	if mb > 1024 {
		mb = 1024
	}
	o.MaxBodyBytes = int64(mb * (1 << 20))
	if o.RetentionDays < 0 {
		o.RetentionDays = 0
	}
	if o.RetentionDays > 3650 {
		o.RetentionDays = 3650
	}
	if len(apiKeys) > 0 {
		o.KeysRaw = strings.Join(apiKeys, "\n")
	}

	// 稳定性参数：下限挡住 0 / 负数 —— 一个 0 秒的超时会让每个请求立刻失败。
	o.TimeoutConnect = clampSecs(floatFlag(fs, "timeout-connect"), 0.5)
	o.TimeoutTTFT = clampSecs(floatFlag(fs, "timeout-ttft"), 0.5)
	o.TimeoutIdle = clampSecs(floatFlag(fs, "timeout-idle"), 0.5)
	o.PoolIdle = clampSecs(floatFlag(fs, "pool-idle"), 1.0)
	if o.PoolMaxIdle < 1 {
		o.PoolMaxIdle = 1
	}
	if boolFlag(fs, "no-keepalive") {
		o.TCPKeepAlive = false
	}
	o.BreakerThreshold = intFlag(fs, "breaker-threshold")
	if o.BreakerThreshold < 0 {
		o.BreakerThreshold = 0
	}
	o.BreakerOpen = clampSecs(floatFlag(fs, "breaker-open"), 0.1)
	o.ConnRetries = intFlag(fs, "conn-retries")
	if o.ConnRetries < 0 {
		o.ConnRetries = 0
	}
	if o.ConnRetries > 10 {
		o.ConnRetries = 10
	}
	o.HTTP2 = boolFlag(fs, "http2")
	// 0 表示关闭（ping / 写超时）或按 Go 默认（ping 等待 15s）；负数按 0 处理。
	o.HTTP2Ping = optionalSecs(floatFlag(fs, "http2-ping"))
	o.HTTP2WriteTimeout = optionalSecs(floatFlag(fs, "http2-write-timeout"))
	o.HTTP2PingTimeout = optionalSecs(floatFlag(fs, "http2-ping-timeout"))
	if o.HTTP2PingTimeout == 0 {
		o.HTTP2PingTimeout = 15 * time.Second
	}
	// 大请求分流阈值：0 表示关闭体积分流；负数按 0，
	// 上限 1024MB 与 --max-request-mb 对齐。
	largeMB := floatFlag(fs, "http2-large-mb")
	if largeMB < 0 {
		largeMB = 0
	}
	if largeMB > 1024 {
		largeMB = 1024
	}
	o.HTTP2LargeBytes = int64(largeMB * (1 << 20))
	o.HTTP3 = boolFlag(fs, "http3")
	o.LogMaxBytes = int64(floatFlag(fs, "log-max-mb") * (1 << 20))

	o.resolveUpstream(fs)

	// 客户端身份要在 provider 定下来之后才能解析：auto 模式要跟着 provider 走。
	// 命令行值覆盖环境变量，--client-header 逐条叠加在 PROXY_CLIENT_HEADERS 之上。
	custom, err := ParseIdentityHeaders(EnvFirst("PROXY_CLIENT_HEADERS"))
	if err != nil {
		return nil, err
	}
	for _, raw := range clientHeaders {
		one, err := ParseIdentityHeaders(raw)
		if err != nil {
			return nil, err
		}
		for k, v := range one {
			custom[k] = v
		}
	}
	mode := firstNonEmpty(stringFlag(fs, "client-identity"), os.Getenv("PROXY_CLIENT_IDENTITY"))
	ua := firstNonEmpty(stringFlag(fs, "client-ua"), os.Getenv("PROXY_CLIENT_UA"))
	o.ClientIdentity = firstNonEmpty(mode, IdentityOpenCode)
	o.ClientUA = ua
	if o.ClientHeaders, err = ResolveIdentity(mode, ua, custom, o.Provider); err != nil {
		return nil, err
	}

	if proxyURL := stringFlag(fs, "upstream-proxy"); proxyURL != "" {
		var w string
		o.Proxy, w = parseProxyConfig(proxyURL, true)
		if w != "" {
			o.Warnings = append(o.Warnings, w)
		}
	}
	if boolFlag(fs, "no-upstream-proxy") {
		o.Proxy.Enabled = false
	}
	// QUIC 走 UDP，HTTP CONNECT / SOCKS5 隧道只搬 TCP，配了代理就用不了 h3。
	// 不报错而是告警后忽略：保持服务能启动，按 HTTP/2 或 HTTP/1.1 正常跑。
	if o.HTTP3 && o.Proxy.Enabled {
		o.Warnings = append(o.Warnings,
			"UPSTREAM_HTTP3=1 需要直连 (QUIC/UDP), 当前启用了上游代理, 已忽略 HTTP/3 (仍按 HTTP/2 或 HTTP/1.1 运行)")
		o.HTTP3 = false
	}
	// QUIC 只承载 HTTPS；上游端点是 http:// 时 h3 传输在发请求时才会报
	// unsupported scheme，这里提前告警并忽略，回落到 h2/h1。
	if o.HTTP3 && !allHTTPS(o.Endpoints.Chat, o.Endpoints.Responses, o.Endpoints.Messages, o.Endpoints.Models) {
		o.Warnings = append(o.Warnings,
			"UPSTREAM_HTTP3=1 需要 https:// 上游地址 (QUIC 只承载 HTTPS), 当前端点包含 http://, 已忽略 HTTP/3 (仍按 HTTP/2 或 HTTP/1.1 运行)")
		o.HTTP3 = false
	}
	if o.MaxSessions < 16 {
		o.MaxSessions = 16
	}
	switch o.SessionMode {
	case "conv", "prefix", "first-user", "off":
	default:
		o.Warnings = append(o.Warnings,
			fmt.Sprintf("PROXY_SESSION_MODE=%q 无效 (应为 conv/prefix/first-user/off), 按 conv 处理", o.SessionMode))
		o.SessionMode = "conv"
	}
	if o.LogMode != "debug" {
		o.LogMode = "prod"
	}
	if o.DBPath == "" {
		o.DBPath = filepath.Join(o.Dir, "metrics.db")
	}
	return o, nil
}

// ErrVersionRequested 由 main 识别并打印版本。
var ErrVersionRequested = errors.New("version requested")

func secs(v float64) time.Duration { return time.Duration(v * float64(time.Second)) }

// allHTTPS 判断所有非空的上游端点是否都是 https://（HTTP/3/QUIC 只承载 HTTPS）。
func allHTTPS(endpoints ...string) bool {
	for _, ep := range endpoints {
		if ep == "" {
			continue
		}
		if !strings.HasPrefix(strings.ToLower(ep), "https://") {
			return false
		}
	}
	return true
}

func clampSecs(v, min float64) time.Duration {
	if v < min {
		v = min
	}
	return secs(v)
}

// optionalSecs 允许 0（表示关闭），负数按 0 处理。
func optionalSecs(v float64) time.Duration {
	if v <= 0 {
		return 0
	}
	return secs(v)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func boolFlag(fs *flag.FlagSet, name string) bool {
	f := fs.Lookup(name)
	if f == nil {
		return false
	}
	b, _ := strconv.ParseBool(f.Value.String())
	return b
}

func floatFlag(fs *flag.FlagSet, name string) float64 {
	f := fs.Lookup(name)
	if f == nil {
		return 0
	}
	v, _ := strconv.ParseFloat(f.Value.String(), 64)
	return v
}

func intFlag(fs *flag.FlagSet, name string) int {
	return int(floatFlag(fs, name))
}

func stringFlag(fs *flag.FlagSet, name string) string {
	f := fs.Lookup(name)
	if f == nil {
		return ""
	}
	return f.Value.String()
}

// resolveUpstream 复刻原来的地址推导顺序：
//
//	显式 *_URL > UPSTREAM_BASE_URL 拼接 > 老变量的完整地址推导 > 默认值
//
// 其中 provider 决定模板，也决定发不发 x-opencode-session。
func (o *Options) resolveUpstream(fs *flag.FlagSet) {
	o.Base = EnvFirst("UPSTREAM_BASE_URL")
	o.BaseNormalized = false
	if o.Base != "" {
		o.Base, o.BaseNormalized = NormalizeBase(o.Base)
	}

	overrides := map[string]string{
		"chat":      EnvFirst("UPSTREAM_CHAT_URL"),
		"responses": EnvFirst("UPSTREAM_RESPONSES_URL", "OPENCODE_UPSTREAM_RESPONSES"),
		"messages":  EnvFirst("UPSTREAM_MESSAGES_URL", "OPENCODE_UPSTREAM_MESSAGES"),
		"google":    EnvFirst("UPSTREAM_GOOGLE_URL", "OPENCODE_UPSTREAM_GOOGLE"),
		"models":    EnvFirst("UPSTREAM_MODELS_URL", "OPENCODE_UPSTREAM_MODELS"),
	}
	legacyChat := EnvFirst("UPSTREAM_URL", "OPENCODE_UPSTREAM")
	// 只设了老地址变量、没设新写法 => 升级上来的老配置，auto 必须继续按
	// OpenCode 处理，否则指向自搭网关时会突然丢掉 x-opencode-session。
	legacy := EnvFirst("OPENCODE_UPSTREAM") != "" &&
		EnvFirst("UPSTREAM_BASE_URL", "UPSTREAM_CHAT_URL", "UPSTREAM_URL") == ""

	inferred := o.Base
	if inferred == "" {
		inferred = firstNonEmpty(overrides["chat"], legacyChat, DefaultBase)
	}
	configured := os.Getenv("UPSTREAM_PROVIDER")
	if v := stringFlag(fs, "upstream-provider"); v != "" {
		configured = v
	}
	o.Provider = ResolveProvider(inferred, configured, legacy)

	if o.Base != "" {
		eps := EndpointsFromBase(o.Base, o.Provider)
		o.Endpoints = Endpoints{
			Chat:      firstNonEmpty(overrides["chat"], eps.Chat),
			Responses: firstNonEmpty(overrides["responses"], eps.Responses),
			Messages:  firstNonEmpty(overrides["messages"], eps.Messages),
			Google:    firstNonEmpty(overrides["google"], eps.Google),
			Models:    firstNonEmpty(overrides["models"], eps.Models),
		}
	} else {
		chat := firstNonEmpty(overrides["chat"], legacyChat, DefaultChat)
		models := ModelsURL(chat)
		google := GoogleURL(chat)
		if chat == DefaultChat {
			models = DefaultModel
			google = DefaultGoogle
		}
		o.Endpoints = Endpoints{
			Chat:      chat,
			Responses: SiblingURL(chat, "responses"),
			Messages:  MessagesURL(chat),
			Google:    google,
			Models:    models,
		}
		if overrides["models"] != "" {
			o.Endpoints.Models = overrides["models"]
		}
		if overrides["responses"] != "" {
			o.Endpoints.Responses = overrides["responses"]
		}
		if overrides["messages"] != "" {
			o.Endpoints.Messages = overrides["messages"]
		}
		if overrides["google"] != "" {
			o.Endpoints.Google = overrides["google"]
		}
		if overrides["chat"] != "" {
			o.Endpoints.Chat = overrides["chat"]
		}
	}

	// 会话头：provider 决定头名与默认开关，显式 1/0 覆盖。
	// （opencode -> x-opencode-session, commandcode -> CommandCode-Session-Id）。
	o.SessionHeaderName, o.SendSessionHeader = defaultSessionHeader(o.Provider)
	raw := strings.TrimSpace(os.Getenv("UPSTREAM_SEND_SESSION_HEADER"))
	auto := raw == "" || strings.EqualFold(raw, "auto")
	if !auto {
		if IsTruthy(raw) {
			o.SendSessionHeader = true
		} else if IsFalsy(raw) {
			o.SendSessionHeader = false
		} else {
			o.Warnings = append(o.Warnings,
				fmt.Sprintf("UPSTREAM_SEND_SESSION_HEADER=%q 无效 (应为 auto/1/0), 按 auto 处理", raw))
		}
	}
	if boolFlag(fs, "session-header") {
		o.SendSessionHeader = true
	}
	if boolFlag(fs, "no-session-header") {
		o.SendSessionHeader = false
	}
}

func splitKeyList(raw string) []string {
	out := []string{}
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r'
	}) {
		if k := strings.TrimSpace(part); k != "" {
			out = append(out, k)
		}
	}
	return out
}
