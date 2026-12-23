// Package upstream 是打给上游的那一层网络：代理、分阶段超时、熔断、连接复用。
//
// 与 Python 版最大的结构差异：连接复用交给 net/http 的 Transport，而不是自己
// 维护空闲连接列表。Transport 已经按 host:port 分池、按 IdleConnTimeout 回收、
// 在拿到已被对端关闭的复用连接时**安全重试**（它只在请求体一个字节都没写出去
// 的情况下重试，所以不会造成二次计费）。手写这套逻辑只会更差。
package upstream

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go/http3"

	"github.com/Jayvinz/simple-llm-router/internal/config"
)

// ErrIdle 表示流式读取时超过 IdleTimeout 没有新数据。
var ErrIdle = errors.New("upstream stream idle timeout")

// RequestError 是 Do 在拿到响应头之前失败时返回的错误，附带连接层的诊断信息。
//
// 只看 err.Error() 分不清失败发生在哪一段：是连连接都没拿到（DNS/建连/TLS/
// 代理握手失败），还是拿到了连接但等响应头时被对端 EOF/重置。尤其要区分
// Reused=true —— 那说明用的是池里的空闲连接，八成是对端悄悄把它关了，属于
// 弱网/网关的空闲回收，和"上游挂了"是两回事。以前这些信息全丢，日志里只剩
// 一句 context canceled / EOF，排查只能靠猜。
type RequestError struct {
	Err       error
	Reused    bool    // 复用了池里的空闲连接
	GotConn   bool    // 已经拿到连接（false = 失败发生在建连/握手阶段）
	ConnMs    float64 // 从发起请求到拿到连接的耗时（含建连/TLS/代理握手）
	ElapsedMs float64 // 从首次发起请求到最终失败的累计耗时（含重试）
	Stage     string  // 失败阶段：dial / proxy_dial / proxy_connect / proxy_socks / tls / response / canceled
	Attempts  int     // 一共尝试了几次（含重试）
}

// stageErr 给拨号 / 代理握手阶段的错误打上阶段标记。Error() 原样返回内层
// 错误，对外文案不变；只有诊断日志会读 Stage。
type stageErr struct {
	stage string
	err   error
}

func (e *stageErr) Error() string { return e.err.Error() }
func (e *stageErr) Unwrap() error { return e.err }

func (e *RequestError) Error() string { return e.Err.Error() }
func (e *RequestError) Unwrap() error { return e.Err }

// TimeoutError 带上是在哪一段超时的：connect / ttft / idle / body。
type TimeoutError struct {
	Kind string
	Err  error
}

func (e *TimeoutError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("upstream %s timeout: %v", e.Kind, e.Err)
	}
	return "upstream " + e.Kind + " timeout"
}

func (e *TimeoutError) Unwrap() error { return e.Err }

// IsTimeout 判断一个错误是不是超时类（映射到 504 而不是 502）。
func IsTimeout(err error) (string, bool) {
	var te *TimeoutError
	if errors.As(err, &te) {
		return te.Kind, true
	}
	if errors.Is(err, ErrIdle) {
		return "idle", true
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "ttft", true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "ttft", true
	}
	return "", false
}

// Config 是上游连接的全部参数。
type Config struct {
	Proxy            config.ProxyConfig
	ConnectTimeout   time.Duration
	TTFTimeout       time.Duration
	IdleTimeout      time.Duration
	PoolIdle         time.Duration
	MaxIdlePerHost   int
	KeepAlive        bool
	BreakerThreshold int
	BreakerOpen      time.Duration
	// RetryConn 是建连阶段失败（还没拿到可用连接、请求字节一个都没发出）后的
	// 额外重试次数。0 表示不重试。拿到连接之后的失败一律不重试（请求可能已
	// 被上游处理，重试有重复生成/重复计费的风险）。
	RetryConn int
	// HTTP2 为 true 时上游连接协商 HTTP/2（ALPN h2），同一上游的并发请求
	// 复用同一条 TLS 连接（多路复用）。默认 false，保持 HTTP/1.1。
	//
	// 中间隔着 HTTP CONNECT / SOCKS5 代理层也不影响：代理只搬 TCP 字节，
	// TLS 握手与 ALPN 是端到端协商的。但 HTTP/3 (QUIC) 走 UDP，穿过 CONNECT
	// 隧道不可用；要走 HTTP/3 请用 Config.HTTP3（仅直连部署可用）。
	//
	// 注意弱网下有一条真实代价：同一 host 的并发流共享一条 TCP 连接，链路
	// 丢包/抖动造成的队头阻塞会同时卡住所有流；HTTP/1.1 每条请求独立连接，
	// 慢请求互不影响。默认关闭就是留给实测后再决定。
	HTTP2 bool
	// HTTP2Ping 是 h2 连接空闲多久没收到帧就发 PING 探活（0 = 关闭）；
	// HTTP2PingTimeout 是等 PING ACK 的超时（0 用 Go 默认 15s）；
	// HTTP2WriteTimeout 是写数据无进展超时（0 = 关闭）。三者在 HTTP2 关闭时无效。
	HTTP2Ping         time.Duration
	HTTP2PingTimeout  time.Duration
	HTTP2WriteTimeout time.Duration
	// HTTP2LargeBodyBytes 是 HTTP/2 开启时“大请求走独立 HTTP/1.1 连接”的
	// 体积阈值：请求体（含图片的请求也一样按整体字节数计算）达到该值，就改走
	// 一条独立的 HTTP/1.1 连接池，不与其他流共享 h2 连接。0 表示关闭体积分流
	// （所有请求都留在 h2 上）。只在 HTTP2 开启且 HTTP3 未生效时生效。
	HTTP2LargeBodyBytes int64
	// HTTP3 为 true 时上游连接改用 HTTP/3（QUIC，UDP 443），语义同 HTTP2 的
	// 多路复用，但走的是 QUIC 的流级复用 + 无队头阻塞的丢包恢复。
	//
	// 只支持直连：QUIC 走 UDP，HTTP CONNECT / SOCKS5 代理隧道只承载 TCP，
	// 因此同时配置了上游代理（Proxy.Enabled）时会忽略 HTTP3（仍按 HTTP2 /
	// HTTP1.1 运行，config.Parse 会给出告警）。HTTP3 生效时忽略 HTTP2 设置。
	// 超时与看门狗语义沿用现有字段：ConnectTimeout 作为 QUIC 握手超时，
	// TTFTimeout 由 doOnce 外的包装层单独限制等响应头，IdleTimeout 由流式
	// 读取看门狗负责。
	HTTP3 bool
}

// Response 是一次上游响应的元信息 + 可读 body。
type Response struct {
	Status   int
	Header   http.Header
	Body     io.ReadCloser
	Reused   bool
	AcqMs    float64
	HdrMs    float64
	Attempts int // 最终成功这发是第几次尝试（>1 表示建连失败后重试过）
}

// Metrics 是给面板看的池指标。
type Metrics struct {
	Requests atomic.Int64
	Reused   atomic.Int64
	Created  atomic.Int64
	Failures atomic.Int64
	Retries  atomic.Int64

	TimeoutConnect atomic.Int64
	TimeoutTTFT    atomic.Int64
	TimeoutIdle    atomic.Int64
	TimeoutBody    atomic.Int64
}

func (m *Metrics) NoteTimeout(kind string) {
	switch kind {
	case "connect":
		m.TimeoutConnect.Add(1)
	case "ttft":
		m.TimeoutTTFT.Add(1)
	case "idle":
		m.TimeoutIdle.Add(1)
	default:
		m.TimeoutBody.Add(1)
	}
}

// Breaker 是按上游主机计的熔断器（closed / open / half_open）。
//
// 为什么按主机而不是全局：三个协议端点常落在同一台网关上，它挂了就该整体快速
// 失败；但用户可能把 messages 指到另一台机器，一台坏不该连累另一台。
// 只把"上游整体不可用"的信号算作失败。401/402/403/429 是 key 或请求本身的
// 问题，交给 key 池淘汰 —— 一个号被限流不代表整台上游挂了。
// breakerProbeTTL 是半开探测名额的兜底有效期。正常情况下每个 Allow 都会
// 由 RecordSuccess / RecordFailure / ReleaseProbe 结清；万一将来新增了提前
// 返回路径忘了结清，过期后也能重新放行探测，而不是永久卡死在半开。
const breakerProbeTTL = 5 * time.Minute

type Breaker struct {
	disabled  bool
	threshold int
	openFor   time.Duration

	mu         sync.Mutex
	fails      int
	state      string // closed | open | half_open
	openUntil  time.Time
	probing    bool
	probeUntil time.Time
	Opened     int64
}

// NewBreaker 造一个熔断器。threshold <= 0 表示显式关闭。
func NewBreaker(threshold int, openFor time.Duration) *Breaker {
	b := &Breaker{disabled: threshold <= 0, threshold: threshold, state: "closed",
		openFor: openFor}
	if b.threshold < 1 {
		b.threshold = 1
	}
	if b.openFor < 100*time.Millisecond {
		b.openFor = 100 * time.Millisecond
	}
	return b
}

// Allow 判断这次能否打上游，返回 (放行, 剩余冷却时间)。
func (b *Breaker) Allow() (bool, time.Duration) {
	if b.disabled {
		return true, 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	switch b.state {
	case "closed":
		return true, 0
	case "open":
		if now.Before(b.openUntil) {
			return false, b.openUntil.Sub(now)
		}
		// 冷却到期 -> 半开，只放一个探测请求出去。
		b.state = "half_open"
		b.probing = true
		b.probeUntil = now.Add(breakerProbeTTL)
		return true, 0
	}
	// half_open：探测还在飞时，其余请求继续快速失败，免得上游刚恢复就被并发
	// 打满、又被判一次 open。探测名额超过兜底有效期未结清就回收重发。
	if b.probing && now.Before(b.probeUntil) {
		left := b.openUntil.Sub(now)
		if left < 0 {
			left = 0
		}
		return false, left
	}
	b.probing = true
	b.probeUntil = now.Add(breakerProbeTTL)
	return true, 0
}

// RecordSuccess 关掉熔断。
func (b *Breaker) RecordSuccess() {
	b.mu.Lock()
	b.fails = 0
	b.state = "closed"
	b.openUntil = time.Time{}
	b.probing = false
	b.probeUntil = time.Time{}
	b.mu.Unlock()
}

// RecordFailure 记一次失败，达到阈值就打开熔断。
func (b *Breaker) RecordFailure() {
	if b.disabled {
		return
	}
	b.mu.Lock()
	b.fails++
	b.probing = false
	b.probeUntil = time.Time{}
	if b.state == "half_open" || b.fails >= b.threshold {
		b.state = "open"
		b.openUntil = time.Now().Add(b.openFor)
		b.Opened++
	}
	b.mu.Unlock()
}

// ReleaseProbe 放弃当前半开探测：探测请求本身被下游取消，没有拿到任何关于
// 上游的结论。既不记成功也不记失败，只是把探测名额还回去，让下一个请求
// 可以继续探测 —— 否则 probing 永远是 true，熔断器会卡死在半开状态。
func (b *Breaker) ReleaseProbe() {
	if b.disabled {
		return
	}
	b.mu.Lock()
	if b.state == "half_open" && b.probing {
		b.probing = false
		b.probeUntil = time.Time{}
	}
	b.mu.Unlock()
}

// State 返回给面板的状态。
func (b *Breaker) State() map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	left := time.Until(b.openUntil).Seconds()
	if left < 0 {
		left = 0
	}
	return map[string]any{
		"state": b.state, "fails": b.fails,
		"open_left": float64(int(left*10+0.5)) / 10,
		"opened":    b.Opened,
	}
}

// Client 是所有上游请求的唯一入口。
type Client struct {
	cfg       Config
	transport *http.Transport
	// h1 只在 HTTP2 开启时创建：请求体达到体积阈值的请求走这条独立的
	// HTTP/1.1 连接池，避免大上传在共享 h2 连接上拖慢/阻塞其他流。
	h1     *http.Transport
	h3     *http3.Transport
	http   *http.Client
	h1HTTP *http.Client

	mu       sync.Mutex
	breakers map[string]*Breaker
	Metrics  Metrics
}

// New 造一个客户端。
func New(cfg Config) *Client {
	if cfg.RetryConn < 0 {
		cfg.RetryConn = 0
	}
	c := &Client{cfg: cfg, breakers: map[string]*Breaker{}}
	dialer := &net.Dialer{
		Timeout:   cfg.ConnectTimeout,
		KeepAlive: 60 * time.Second,
	}
	if !cfg.KeepAlive {
		dialer.KeepAlive = -1
	}
	d := &proxyDialer{cfg: cfg, base: dialer}
	// TLS 配置两份传输（HTTP/1.1+HTTP/2 的 Transport 与 HTTP/3）共用同一个对象：
	// 会话缓存只有一份，测试里在首次请求前改 InsecureSkipVerify 也能同时生效。
	tlsCfg := &tls.Config{
		// 会话复用：TLS 1.3 走 PSK、1.2 走 session ticket，重连时省掉整轮
		// 握手。Go 默认**不**开客户端会话缓存，所以不加这行的话，每条新
		// 连接都要重新握手 —— 而握手正是弱网里最脆的一段（实测同一个网关
		// 握手 0.5~5.9s，TTFB 才 0.6s）。连接池能复用当然最好，但池空之后
		// 第一条连接必然要握，会话缓存让那一次也只花 1 个 RTT 而不是 2 个。
		ClientSessionCache: tls.NewLRUClientSessionCache(128),
		MinVersion:         tls.VersionTLS12,
	}
	c.transport = &http.Transport{
		DialContext:           d.DialContext,
		MaxIdleConns:          cfg.MaxIdlePerHost * 4,
		MaxIdleConnsPerHost:   cfg.MaxIdlePerHost,
		IdleConnTimeout:       cfg.PoolIdle,
		TLSHandshakeTimeout:   cfg.ConnectTimeout,
		ExpectContinueTimeout: time.Second,
		ResponseHeaderTimeout: cfg.TTFTimeout,
		// 关掉压缩：我们自己发 Accept-Encoding: identity，上游按字节回什么
		// 我们就转发什么，中间不要再被透明解压改一遍。
		DisableCompression: true,
		// 默认保持 HTTP/1.1（Config.HTTP2 关闭）：行为与以往一致，且弱网下
		// 同一 TCP 上的并发流会被一次丢包一起拖住（队头阻塞），不像每条请求
		// 独立连接那样互不影响。显式打开后用 ALPN 协商 h2；池指标
		// （created/reused）、idle 看门狗与连接池空闲回收在 h2 下语义不变，
		// 已由 http2_test.go 覆盖。
		ForceAttemptHTTP2: cfg.HTTP2,
		TLSClientConfig:   tlsCfg,
	}
	if !cfg.HTTP2 {
		// 空 map 是 net/http 文档里"显式禁用 HTTP/2"的写法：即使上游 ALPN
		// 选了 h2 也不会用它，始终 HTTP/1.1。
		c.transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	}
	// HTTP2 打开时 TLSNextProto 保持 nil，Transport 会在首次请求时自动装载
	// 内置的 HTTP/2 实现：通过上面的 DialContext 先拿到 TCP（直连 / CONNECT
	// 隧道 / SOCKS5 隧道），再由 Transport 自己握手并把 ALPN h2 的连接升级
	// 成多路复用。代理层全程只搬字节，不参与 TLS 与 ALPN 协商。
	//
	// 探活（SendPingTimeout）与写超时（WriteByteTimeout）是 HTTP2Config 里
	// 的客户端字段：空闲到点由 h2 实现自己发 PING 帧（不是 HTTP 请求，
	// 不耗上游额度），收不到 ACK 就关掉这条连接，下一次请求自动重建；
	// 写超时则在隧道半死、数据写不动时兜底。都只在 HTTP2 打开时配置。
	if cfg.HTTP2 && (cfg.HTTP2Ping > 0 || cfg.HTTP2WriteTimeout > 0) {
		c.transport.HTTP2 = &http.HTTP2Config{
			SendPingTimeout:  cfg.HTTP2Ping,
			PingTimeout:      cfg.HTTP2PingTimeout,
			WriteByteTimeout: cfg.HTTP2WriteTimeout,
		}
	}
	// HTTP3 生效时整条上游请求改走 QUIC（忽略 HTTP2 设置）；代理隧道过不了
	// UDP，所以配置了上游代理时不用 h3，仍按 HTTP2 / HTTP1.1 走。
	h3Active := cfg.HTTP3 && !cfg.Proxy.Enabled
	var rt http.RoundTripper = c.transport
	if h3Active {
		h3tr, h3rt := newHTTP3Transport(cfg, tlsCfg)
		c.h3 = h3tr
		rt = h3rt
	}
	noRedirect := func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	c.http = &http.Client{Transport: rt, CheckRedirect: noRedirect}
	// HTTP/2 开启时再建一条独立的 HTTP/1.1 传输，专门承接达到体积阈值的
	// 大请求：h2 把同一上游的所有流放在一条 TCP 上，大上传会占满共享的拥塞
	// 窗口与连接级流控窗口，TCP 丢包时还会队头阻塞所有流。把这类请求拆到
	// 独立连接（每条请求各自一个 HTTP/1.1 连接池）后，小请求继续享受 h2
	// 多路复用，大请求只影响自己。
	if cfg.HTTP2 && !h3Active {
		// TLS 配置必须克隆一份**独立的会话缓存**：如果和 h2 传输共用同一个
		// ClientSessionCache，h1 连接会恢复出一条按 h2 ALPN 协商过的会话，
		// 服务端以为客户端要说 h2、客户端却按 HTTP/1.1 发请求，直接握手错乱。
		h1TLS := tlsCfg.Clone()
		h1TLS.ClientSessionCache = tls.NewLRUClientSessionCache(128)
		t := &http.Transport{
			DialContext:           d.DialContext,
			MaxIdleConns:          cfg.MaxIdlePerHost * 4,
			MaxIdleConnsPerHost:   cfg.MaxIdlePerHost,
			IdleConnTimeout:       cfg.PoolIdle,
			TLSHandshakeTimeout:   cfg.ConnectTimeout,
			ExpectContinueTimeout: time.Second,
			ResponseHeaderTimeout: cfg.TTFTimeout,
			DisableCompression:    true,
			ForceAttemptHTTP2:     false,
			TLSClientConfig:       h1TLS,
			// 空 map 显式禁用 HTTP/2：即使上游 ALPN 选 h2 也只用 HTTP/1.1。
			TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{},
		}
		c.h1 = t
		c.h1HTTP = &http.Client{Transport: t, CheckRedirect: noRedirect}
	}
	return c
}

// BreakerFor 返回某个端点主机对应的熔断器（同一台机器共用一个）。
func (c *Client) BreakerFor(rawURL string) *Breaker {
	key := config.HostKey(rawURL)
	c.mu.Lock()
	defer c.mu.Unlock()
	b, ok := c.breakers[key]
	if !ok {
		b = NewBreaker(c.cfg.BreakerThreshold, c.cfg.BreakerOpen)
		c.breakers[key] = b
	}
	return b
}

// Stats 是面板需要的池指标。chatURL 决定用哪个熔断器的状态。
func (c *Client) Stats(chatURL string) map[string]any {
	req := c.Metrics.Requests.Load()
	reuse, fail := 0.0, 0.0
	if req > 0 {
		reuse = float64(c.Metrics.Reused.Load()) / float64(req)
	}
	// failures 按“请求”记（重试成功不算失败），所以分母用逻辑请求数：
	// 尝试数 req 里每多一次重试就多计一次 Requests，减掉 Retries 才是请求数。
	if logical := req - c.Metrics.Retries.Load(); logical > 0 {
		fail = float64(c.Metrics.Failures.Load()) / float64(logical)
	}
	breaker := map[string]any{}
	if chatURL != "" {
		breaker = c.BreakerFor(chatURL).State()
	}
	return map[string]any{
		"reused":       c.Metrics.Reused.Load(),
		"created":      c.Metrics.Created.Load(),
		"requests":     req,
		"failures":     c.Metrics.Failures.Load(),
		"retries":      c.Metrics.Retries.Load(),
		"reuse_rate":   round4(reuse),
		"failure_rate": round4(fail),
		"timeouts": map[string]int64{
			"connect": c.Metrics.TimeoutConnect.Load(),
			"ttft":    c.Metrics.TimeoutTTFT.Load(),
			"idle":    c.Metrics.TimeoutIdle.Load(),
			"body":    c.Metrics.TimeoutBody.Load(),
		},
		"breaker": breaker,
	}
}

func round4(v float64) float64 {
	return float64(int(v*10000+0.5)) / 10000
}

func msDur(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000.0
}

// Close 关掉空闲连接。
func (c *Client) Close() {
	c.transport.CloseIdleConnections()
	if c.h1 != nil {
		c.h1.CloseIdleConnections()
	}
	if c.h3 != nil {
		_ = c.h3.Close()
	}
}

// bypassH2 判断这次请求是否走独立的 HTTP/1.1 传输：只看请求体是否达到体积
// 阈值（含图片的请求同样按请求体整体字节数判断）。只在 h1 传输确实存在
// （HTTP2 开启且未走 h3）时有效；阈值 0 表示不按体积分流。
func (c *Client) bypassH2(body []byte) bool {
	return c.cfg.HTTP2LargeBodyBytes > 0 && int64(len(body)) >= c.cfg.HTTP2LargeBodyBytes
}

// Do 发一次请求。body 必须是完整字节（上游请求体在内存里本来就只有一份）。
//
// 超时按阶段生效：
//
//	建连   -> Dialer.Timeout / TLSHandshakeTimeout（含代理握手）
//	等响应头 -> Transport.ResponseHeaderTimeout
//	读 body -> 由 Stream 的 idle 看门狗负责
//
// 建连阶段失败（还没拿到连接、请求字节一个都没发出去）会按 Config.RetryConn
// 重试：弱网 / 代理节点抖动时这类 EOF 往往换个新连接就好，而且重试绝对安全
// —— 上游还没收到任何字节，不会重复生成、不会重复计费。拿到连接之后的失败
// 不重试（请求可能已经被上游处理）。
func (c *Client) Do(ctx context.Context, method, rawURL string,
	body []byte, headers map[string]string) (*Response, error) {

	maxAttempts := c.cfg.RetryConn + 1
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	first := time.Now()
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if attempt > 1 {
			if ctx.Err() != nil {
				return nil, lastErr
			}
			c.Metrics.Retries.Add(1)
		}
		resp, err := c.doOnce(ctx, method, rawURL, body, headers)
		if err == nil {
			resp.Attempts = attempt
			return resp, nil
		}
		lastErr = err
		var re *RequestError
		if errors.As(err, &re) {
			re.Attempts = attempt
			re.ElapsedMs = msDur(time.Since(first))
		}
		if !retryableConnFailure(err) || attempt >= maxAttempts {
			// 失败按“请求”记：重试成功的不算失败，一次请求最多记 1 次；
			// 下游自己取消 / deadline 到期不算上游失败。
			if !callerCanceledErr(ctx, err) {
				c.Metrics.Failures.Add(1)
			}
			return nil, lastErr
		}
	}
	return nil, lastErr
}

// doOnce 是 Do 的单次尝试。
func (c *Client) doOnce(ctx context.Context, method, rawURL string,
	body []byte, headers map[string]string) (*Response, error) {

	req, err := http.NewRequestWithContext(ctx, method, rawURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	var reused, dialStarted bool
	var acqStart, hdrAt time.Time
	start := time.Now()
	trace := &httptrace.ClientTrace{
		// HTTP/3（quic-go）并发冷启动时只有真正发起握手的那个请求会收到
		// ConnectStart/TLSHandshakeStart，其余等在同一次握手上的请求拿到
		// GotConn 时 Reused 仍是 false；用 dialStarted 区分：没发起拨号却
		// 拿到连接说明连接是共享来的，按 reused 记，口径与 h2 一致。
		// h1/h2 不走这段逻辑，仍以 GotConn.Reused 为准。
		ConnectStart:      func(string, string) { dialStarted = true },
		TLSHandshakeStart: func() { dialStarted = true },
		GotConn: func(info httptrace.GotConnInfo) {
			// DialContext 会为“建连 + 代理握手 + TLS”整体设一个绝对截止
			// 时间（共用 ConnectTimeout）。连接就绪后必须清掉它，否则后续
			// 等响应头 / 流式读取会被这个早已过去的 deadline 截断。
			// HTTP/3 的连接不是 net.Conn（quic-go 的 fakeConn 不支持
			// SetDeadline，调用会 panic），而且它也不走 proxyDialer 的
			// 建连预算，跳过。
			if c.h3 == nil && info.Conn != nil {
				_ = info.Conn.SetDeadline(time.Time{})
			}
			if c.h3 != nil {
				reused = !dialStarted
			} else {
				reused = info.Reused
			}
			acqStart = time.Now()
		},
		GotFirstResponseByte: func() { hdrAt = time.Now() },
	}
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))

	c.Metrics.Requests.Add(1)
	client := c.http
	if c.h1HTTP != nil && c.bypassH2(body) {
		client = c.h1HTTP
	}
	resp, err := client.Do(req)
	if err != nil {
		// 下游自己取消、或下游给这个请求设的 deadline 到期：不是上游的故障。
		callerGone := callerCanceledErr(ctx, err)
		re := &RequestError{Err: err, Reused: reused, GotConn: !acqStart.IsZero(),
			ElapsedMs: msDur(time.Since(start))}
		if re.GotConn {
			re.ConnMs = msDur(acqStart.Sub(start))
		}
		re.Stage = failureStage(err, re.GotConn, callerGone)
		if c.h3 != nil && !re.GotConn && re.Stage == "tls" {
			// h3 下拿不到连接的错误都出在 QUIC 握手 / UDP 建连，不存在 TCP 层
			// 或代理握手；单独标成 quic，日志里能和 h1/h2 的 tls 阶段区分开。
			re.Stage = "quic"
		}
		if !callerGone {
			if kind, ok := IsTimeout(err); ok {
				// 还没拿到连接就超时是建连超时（connect），拿到连接后是等响应头超时。
				if !re.GotConn && kind == "ttft" {
					kind = "connect"
				}
				c.Metrics.NoteTimeout(kind)
				re.Err = &TimeoutError{Kind: kind, Err: err}
			}
		}
		// Failures 不在单次尝试里累加：由 Do 在确认不再重试（最终失败）后
		// 记一次，重试成功的请求不算失败。
		return nil, re
	}
	if reused {
		c.Metrics.Reused.Add(1)
	} else {
		c.Metrics.Created.Add(1)
	}
	acq := 0.0
	if !acqStart.IsZero() {
		acq = float64(acqStart.Sub(start).Microseconds()) / 1000.0
	}
	hdr := float64(time.Since(start).Microseconds()) / 1000.0
	if !hdrAt.IsZero() {
		hdr = float64(hdrAt.Sub(start).Microseconds()) / 1000.0
	}
	return &Response{Status: resp.StatusCode, Header: resp.Header,
		Body: resp.Body, Reused: reused, AcqMs: acq, HdrMs: hdr}, nil
}

// retryableConnFailure 判断一次 Do 失败是否属于“还没拿到可用连接、请求字节
// 一个都没发出去”的建连阶段失败 —— 只有这类失败可以安全重试：
//   - GotConn=false：连接都没拿到，更谈不上把请求写出去；
//   - 不是下游取消（ctx 已经没了，重试没有意义，要立刻收手）；
//   - 不是超时（已经等完一整个超时预算，再重试会把下游拖得更久）。
func retryableConnFailure(err error) bool {
	var re *RequestError
	if !errors.As(err, &re) || re.GotConn {
		return false
	}
	if _, isTimeout := IsTimeout(err); isTimeout {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return true
}

// failureStage 把 Do 的失败归到具体阶段，供诊断日志区分：
//
//	canceled      —— 下游取消（请求 ctx 已结束）
//	dial          —— 直连 TCP 建连失败
//	proxy_dial    —— 连不上本地代理
//	proxy_connect —— HTTP 代理 CONNECT 隧道握手失败
//	proxy_socks   —— SOCKS5 握手失败
//	tls           —— TCP/隧道已通，但到目标的 TLS 握手失败（或被断开）
//	response      —— 已拿到连接，写请求 / 等响应头期间失败
func failureStage(err error, gotConn, callerGone bool) string {
	if callerGone {
		return "canceled"
	}
	if gotConn {
		return "response"
	}
	var se *stageErr
	if errors.As(err, &se) {
		return se.stage
	}
	return "tls"
}

// callerCanceledErr 判断一次失败是不是下游自己造成的：请求 ctx 被取消，或者
// 下游给请求设的 deadline 到期。两种都不算上游失败、不计超时。
//
// 只看 ctx.Err()，不能看 errors.Is(err, context.DeadlineExceeded)：Go 的
// ResponseHeaderTimeout 错误（timeoutError）故意 Is(DeadlineExceeded)=true，
// 那是上游等响应头超时，不是下游到期。ctx 真到期时 ctx.Err() 一定非空。
func callerCanceledErr(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, context.Canceled)
}

// ReadAll 读完 body，每两个 chunk 之间受 idle 预算约束。
//
// 非流式响应用它：非流式通常不大，但弱网下可能卡在传输中途，卡住就该按
// 超时失败，而不是让下游干等。
func (c *Client) ReadAll(body io.Reader, idle time.Duration) ([]byte, error) {
	var buf bytes.Buffer
	err := streamPump(body, idle, 0, nil, func(chunk []byte) error {
		buf.Write(chunk)
		return nil
	})
	return buf.Bytes(), err
}

// StreamCoalesced 把“终止帧 + 紧随其后的结束块”合并成
// 一次回调。
//
// 背景：deepseek-v4.1-flash-eco 把 finish_reason 帧和 data: [DONE] 分成两个
// 上游块、间隔约 1ms；客户端（WorkBuddy）读到 finish_reason 立刻关流。代理
// 逐块写出时，第二次写正好撞上已关闭的连接，被记成 499。把它们攒到结束标记
// 后一次写出，客户端一次读到完整收尾。
//
// classify 按上游原始块顺序调用一次（可维护跨块状态），返回这一块是否包含
// 终止帧、是否包含 [DONE]。延迟上限为 grace —— 上游不再发后续块时，grace
// 到期就把已攒的块原样写出，不让尾帧被无限期扣住。
func (c *Client) StreamCoalesced(body io.Reader, idle, grace time.Duration,
	classify func([]byte) (finish, done bool), onChunk func([]byte) error) error {
	return streamPump(body, idle, grace, classify, onChunk)
}

func streamPump(r io.Reader, idle, grace time.Duration,
	classify func([]byte) (finish, done bool), onChunk func([]byte) error) error {
	type chunk struct {
		data []byte
		err  error
	}
	done := make(chan struct{})
	defer close(done)
	ch := make(chan chunk)

	go func() {
		buf := make([]byte, 32<<10)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				data := make([]byte, n)
				copy(data, buf[:n])
				select {
				case ch <- chunk{data: data}:
				case <-done:
					return
				}
			}
			if err != nil {
				select {
				case ch <- chunk{err: err}:
				case <-done:
				}
				return
			}
		}
	}()

	timer := time.NewTimer(idle)
	defer timer.Stop()
	resetIdle := func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(idle)
	}

	var graceTimer *time.Timer
	var graceC <-chan time.Time
	var held []byte
	stopGrace := func() {
		if graceTimer != nil {
			graceTimer.Stop()
		}
		graceC = nil
	}
	defer stopGrace()
	startGrace := func() {
		if graceTimer == nil {
			graceTimer = time.NewTimer(grace)
		} else {
			graceTimer.Reset(grace)
		}
		graceC = graceTimer.C
	}
	flushHeld := func() error {
		stopGrace()
		if held == nil {
			return nil
		}
		data := held
		held = nil
		return onChunk(data)
	}

	for {
		select {
		case c := <-ch:
			if c.err != nil {
				if held != nil {
					if err := flushHeld(); err != nil {
						return err
					}
				}
				if errors.Is(c.err, io.EOF) {
					return nil
				}
				return c.err
			}
			var finish, hasDone bool
			if classify != nil {
				finish, hasDone = classify(c.data)
			}
			if held == nil {
				if finish && !hasDone && grace > 0 {
					held = append([]byte(nil), c.data...)
					startGrace()
					resetIdle()
					continue
				}
				if err := onChunk(c.data); err != nil {
					return err
				}
				resetIdle()
				continue
			}
			held = append(held, c.data...)
			if hasDone {
				if err := flushHeld(); err != nil {
					return err
				}
				resetIdle()
			}
		case <-graceC:
			graceC = nil
			if err := flushHeld(); err != nil {
				return err
			}
		case <-timer.C:
			if held != nil {
				if err := flushHeld(); err != nil {
					return err
				}
			}
			return ErrIdle
		}
	}
}

// proxyDialer 把上游代理塞进 DialContext。
//
// 两种协议：
//   - http/https -> 走 CONNECT 隧道。目标是 https 时 TLS 由上层 Transport
//     做，Host / SNI 仍是真正的主机名 —— 否则上游看到的是代理地址，虚拟主机
//     路由会直接 404。
//   - socks5/socks5h -> 内置最小握手，域名交给代理解析（remote DNS），这样
//     代理后面的服务可以只有内网名。
type proxyDialer struct {
	cfg  Config
	base *net.Dialer
}

func (d *proxyDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	p := d.cfg.Proxy
	timeout := d.cfg.ConnectTimeout
	var deadline time.Time
	dctx := ctx
	if timeout > 0 {
		// 建连总预算：DNS + TCP + 代理握手 + TLS 共用同一个截止时间。
		// 每段各自计时会让最坏耗时变成 3×ConnectTimeout。
		deadline = time.Now().Add(timeout)
		var cancel context.CancelFunc
		dctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	// arm 把手上的连接绑到同一个绝对截止时间上：返回给 net/http 的
	// Transport 之后就会拿它做 TLS 握手，这一次也要算进总预算。
	// 连接就绪时由 doOnce 的 GotConn 回调清除（见那里）。
	arm := func(c net.Conn) {
		if timeout > 0 {
			_ = c.SetDeadline(deadline)
		}
	}
	remaining := func() time.Duration {
		if timeout <= 0 {
			return timeout
		}
		r := time.Until(deadline)
		if r < time.Millisecond {
			r = time.Millisecond
		}
		return r
	}
	if !p.Enabled || p.Host == "" {
		conn, err := d.base.DialContext(dctx, network, addr)
		if err != nil {
			return nil, &stageErr{stage: "dial", err: err}
		}
		arm(conn)
		return conn, nil
	}
	proxyAddr := net.JoinHostPort(p.Host, strconv.Itoa(p.Port))
	conn, err := d.base.DialContext(dctx, network, proxyAddr)
	if err != nil {
		return nil, &stageErr{stage: "proxy_dial", err: err}
	}
	if timeout > 0 {
		_ = conn.SetDeadline(deadline)
	}
	// https 代理需要先和代理本身做 TLS 握手，否则会把明文 CONNECT 发给
	// 一个期待 TLS 的端口（表现为莫名断连）。
	if p.Scheme == "https" {
		tlsConn := tls.Client(conn, &tls.Config{
			ServerName: p.Host,
			MinVersion: tls.VersionTLS12,
		})
		if err := tlsConn.HandshakeContext(dctx); err != nil {
			_ = conn.Close()
			return nil, &stageErr{stage: "proxy_connect",
				err: fmt.Errorf("proxy TLS handshake: %w", err)}
		}
		conn = tlsConn
	}
	if p.IsSOCKS {
		if err := socks5Handshake(conn, addr, p, remaining()); err != nil {
			_ = conn.Close()
			return nil, &stageErr{stage: "proxy_socks", err: err}
		}
		arm(conn)
		return conn, nil
	}
	wrapped, err := httpConnect(conn, addr, p, remaining())
	if err != nil {
		_ = conn.Close()
		return nil, &stageErr{stage: "proxy_connect", err: err}
	}
	arm(wrapped)
	return wrapped, nil
}

func socks5Handshake(conn net.Conn, addr string, p config.ProxyConfig, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	_ = conn.SetDeadline(deadline)
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return err
	}
	hasAuth := p.User != "" || p.Password != ""
	greeting := []byte{0x05, 0x01, 0x00}
	if hasAuth {
		greeting = []byte{0x05, 0x02, 0x00, 0x02}
	}
	if _, err := conn.Write(greeting); err != nil {
		return err
	}
	reply := make([]byte, 2)
	if _, err := io.ReadFull(conn, reply); err != nil {
		return err
	}
	if reply[0] != 0x05 {
		return errors.New("SOCKS5: bad greeting")
	}
	switch reply[1] {
	case 0xFF:
		return errors.New("SOCKS5: no acceptable auth method")
	case 0x02:
		user := []byte(p.User)
		if len(user) > 255 {
			user = user[:255]
		}
		pass := []byte(p.Password)
		if len(pass) > 255 {
			pass = pass[:255]
		}
		msg := append([]byte{0x01, byte(len(user))}, user...)
		msg = append(msg, byte(len(pass)))
		msg = append(msg, pass...)
		if _, err := conn.Write(msg); err != nil {
			return err
		}
		authReply := make([]byte, 2)
		if _, err := io.ReadFull(conn, authReply); err != nil {
			return err
		}
		if authReply[1] != 0 {
			return errors.New("SOCKS5: authentication failed")
		}
	}

	var target []byte
	if ip := net.ParseIP(host); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			target = append([]byte{0x01}, ip4...)
		} else {
			target = append([]byte{0x04}, ip.To16()...)
		}
	} else {
		hb := []byte(host)
		if len(hb) > 255 {
			hb = hb[:255]
		}
		target = append([]byte{0x03, byte(len(hb))}, hb...)
	}
	req := append([]byte{0x05, 0x01, 0x00}, target...)
	req = binary.BigEndian.AppendUint16(req, uint16(port))
	if _, err := conn.Write(req); err != nil {
		return err
	}
	head := make([]byte, 4)
	if _, err := io.ReadFull(conn, head); err != nil {
		return err
	}
	if head[0] != 0x05 || head[1] != 0x00 {
		return fmt.Errorf("SOCKS5: connect rejected (reply=%v)", head[:2])
	}
	var tail int
	switch head[3] {
	case 0x01:
		tail = 4
	case 0x03:
		one := make([]byte, 1)
		if _, err := io.ReadFull(conn, one); err != nil {
			return err
		}
		tail = int(one[0])
	case 0x04:
		tail = 16
	default:
		return fmt.Errorf("SOCKS5: unknown address type %d", head[3])
	}
	// 绑定的地址 + 端口，本代理用不到
	if _, err := io.CopyN(io.Discard, conn, int64(tail+2)); err != nil {
		return err
	}
	return conn.SetDeadline(time.Time{})
}

// bufferedConn 把 bufio.Reader 里已经预读、尚未消费的字节保留在 Read 路径里。
// 只在 CONNECT 响应之后确实有多余字节时才用到。
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

func httpConnect(conn net.Conn, addr string, p config.ProxyConfig, timeout time.Duration) (net.Conn, error) {
	_ = conn.SetDeadline(time.Now().Add(timeout))
	var b strings.Builder
	fmt.Fprintf(&b, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", addr, addr)
	if auth := p.AuthHeader(); auth != "" {
		fmt.Fprintf(&b, "Proxy-Authorization: %s\r\n", auth)
	}
	b.WriteString("\r\n")
	if _, err := conn.Write([]byte(b.String())); err != nil {
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("proxy CONNECT failed: %s", resp.Status)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	// 读 CONNECT 响应时 bufio 可能把紧接着到达的字节（代理提前吐的数据）一并
	// 预读进缓冲；直接返回裸 conn 会把它们吞掉。把读端一起交出去。
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, r: br}, nil
	}
	return conn, nil
}
