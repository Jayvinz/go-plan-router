package upstream

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jayvinz/simple-llm-router/internal/config"
)

// newHTTP2TestClient 造一个开启 HTTP/2 的客户端。测试服务器用 httptest 的
// 自签证书，所以需要 insecure 时关掉校验 —— 必须在首次请求之前改，
// Transport 懒加载 HTTP/2 时会读取这份 TLSClientConfig。
func newHTTP2TestClient(p config.ProxyConfig, insecure bool) *Client {
	c := New(Config{
		Proxy: p, ConnectTimeout: 3 * time.Second, TTFTimeout: 3 * time.Second,
		IdleTimeout: 2 * time.Second, PoolIdle: 30 * time.Second,
		MaxIdlePerHost: 8, KeepAlive: true, BreakerThreshold: 0,
		HTTP2: true,
	})
	if insecure {
		c.transport.TLSClientConfig.InsecureSkipVerify = true
		if c.h1 != nil {
			c.h1.TLSClientConfig.InsecureSkipVerify = true
		}
	}
	return c
}

// startH2Backend 起一个支持 h2 的 TLS 上游（httptest EnableHTTP2），并统计
// 服务端新建了多少条 TCP 连接 —— 多路复用是否生效，看这个数就知道。
func startH2Backend(t *testing.T, h http.Handler) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	accepts := &atomic.Int32{}
	srv := httptest.NewUnstartedServer(h)
	srv.EnableHTTP2 = true
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			accepts.Add(1)
		}
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, accepts
}

func proxyConfigFor(t *testing.T, addr string) config.ProxyConfig {
	t.Helper()
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	return config.ProxyConfig{Scheme: "http", Enabled: true, Host: host, Port: port}
}

func doGetBody(t *testing.T, c *Client, url string) string {
	t.Helper()
	resp, err := c.Do(context.Background(), "GET", url, nil, nil)
	if err != nil {
		t.Fatalf("Do %s: %v", url, err)
	}
	body, err := c.ReadAll(resp.Body, 2*time.Second)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	return string(body)
}

// TestHTTP2MultiplexesOnOneConnection 守住开启后的核心收益：同一上游的并发
// 请求共用一条 TLS 连接（一条 TCP、一次握手），且 5 个请求的指标口径仍是
// 1 个 created + 4 个 reused。
func TestHTTP2MultiplexesOnOneConnection(t *testing.T) {
	var proto2, protoOther, inFlight, maxInFlight atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 {
			proto2.Add(1)
		} else {
			protoOther.Add(1)
		}
		cur := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		// 睡一下，让并发请求在服务端真正重叠 —— 重叠了才证明是流级复用，
		// 而不是排队走完一条 HTTP/1.1 连接。
		time.Sleep(40 * time.Millisecond)
		_, _ = io.WriteString(w, "ok")
	})
	srv, accepts := startH2Backend(t, handler)
	c := newHTTP2TestClient(config.ProxyConfig{}, true)
	defer c.Close()

	doGetBody(t, c, srv.URL)

	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := c.Do(context.Background(), "GET", srv.URL, nil, nil)
			if err != nil {
				errs <- err
				return
			}
			_, err = c.ReadAll(resp.Body, 2*time.Second)
			_ = resp.Body.Close()
			if err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("并发请求失败: %v", err)
	}
	if proto2.Load() != 5 || protoOther.Load() != 0 {
		t.Fatalf("5 个请求应全部走 HTTP/2: h2=%d 其他=%d", proto2.Load(), protoOther.Load())
	}
	if got := accepts.Load(); got != 1 {
		t.Fatalf("5 个请求应共用 1 条连接, 实际建了 %d 条", got)
	}
	if maxInFlight.Load() < 2 {
		t.Fatalf("并发请求没有在服务端重叠, 无法证明多路复用")
	}
	st := c.Stats(srv.URL)
	if st["created"].(int64) != 1 || st["reused"].(int64) != 4 {
		t.Fatalf("指标应对应 1 条连接 / 4 次复用, 得到 created=%v reused=%v",
			st["created"], st["reused"])
	}
	if st["requests"].(int64) != 5 {
		t.Fatalf("requests = %v, want 5", st["requests"])
	}
}

// TestHTTP1DefaultStillUsesHTTP11 守住开关默认关闭：不设 HTTP2 时，哪怕上游
// 支持 h2，也只走 HTTP/1.1（行为与改动前完全一致）。
func TestHTTP1DefaultStillUsesHTTP11(t *testing.T) {
	var proto1, proto2 atomic.Int32
	srv, accepts := startH2Backend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 {
			proto2.Add(1)
		} else {
			proto1.Add(1)
		}
		_, _ = io.WriteString(w, "ok")
	}))
	c := newTestClient(config.ProxyConfig{}, time.Second)
	c.transport.TLSClientConfig.InsecureSkipVerify = true
	defer c.Close()
	doGetBody(t, c, srv.URL)
	doGetBody(t, c, srv.URL)
	if proto2.Load() != 0 || proto1.Load() != 2 {
		t.Fatalf("默认应保持 HTTP/1.1: h1=%d h2=%d", proto1.Load(), proto2.Load())
	}
	if accepts.Load() != 1 {
		t.Fatalf("HTTP/1.1 下两次请求应复用 1 条连接, 实际 %d 条", accepts.Load())
	}
}

func doPostBody(t *testing.T, c *Client, ctx context.Context, url string, body []byte) string {
	t.Helper()
	resp, err := c.Do(ctx, "POST", url, body, map[string]string{"Content-Type": "application/json"})
	if err != nil {
		t.Fatalf("Do POST: %v", err)
	}
	out, err := c.ReadAll(resp.Body, 2*time.Second)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	return string(out)
}

// TestHTTP2HeavyRequestsUseDedicatedH1 守住分流规则：HTTP/2 开启时，请求体
// 达到阈值的请求走独立的 HTTP/1.1 连接；小请求继续走 h2 且复用同一条连接，
// 不与大上传挤在一条 TCP 上。
func TestHTTP2HeavyRequestsUseDedicatedH1(t *testing.T) {
	var h2Count, h1Count atomic.Int32
	srv, accepts := startH2Backend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 {
			h2Count.Add(1)
		} else {
			h1Count.Add(1)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, "ok")
	}))
	c := New(Config{
		ConnectTimeout: 3 * time.Second, TTFTimeout: 3 * time.Second,
		IdleTimeout: 2 * time.Second, PoolIdle: 30 * time.Second,
		MaxIdlePerHost: 8, KeepAlive: true, BreakerThreshold: 0,
		HTTP2: true, HTTP2LargeBodyBytes: 1024,
	})
	c.transport.TLSClientConfig.InsecureSkipVerify = true
	c.h1.TLSClientConfig.InsecureSkipVerify = true
	defer c.Close()

	ctx := context.Background()
	small := []byte(`{"a":1}`)
	big := bytes.Repeat([]byte("x"), 1024)
	for range 2 {
		if got := doPostBody(t, c, ctx, srv.URL, small); got != "ok" {
			t.Fatalf("小请求返回 %q", got)
		}
	}
	if got := doPostBody(t, c, ctx, srv.URL, big); got != "ok" {
		t.Fatalf("大请求返回 %q", got)
	}
	if got := doPostBody(t, c, ctx, srv.URL, small); got != "ok" {
		t.Fatalf("小请求返回 %q", got)
	}
	if h2Count.Load() != 3 || h1Count.Load() != 1 {
		t.Fatalf("分流不对: h2=%d (want 3) h1=%d (want 1)", h2Count.Load(), h1Count.Load())
	}
	// 1 条共享 h2 连接 + 1 条独立 h1 连接。
	if got := accepts.Load(); got != 2 {
		t.Fatalf("连接数 = %d, want 2 (1 h2 + 1 h1)", got)
	}
}

// TestHTTP2LargeThresholdZeroDisablesSizeBypass 守住 0 = 关闭体积分流的语义：
// 所有请求（无论多大）都留在 h2 上。
func TestHTTP2LargeThresholdZeroDisablesSizeBypass(t *testing.T) {
	var h2Count, h1Count atomic.Int32
	srv, _ := startH2Backend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 {
			h2Count.Add(1)
		} else {
			h1Count.Add(1)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, "ok")
	}))
	c := New(Config{
		ConnectTimeout: 3 * time.Second, TTFTimeout: 3 * time.Second,
		IdleTimeout: 2 * time.Second, PoolIdle: 30 * time.Second,
		MaxIdlePerHost: 8, KeepAlive: true, BreakerThreshold: 0,
		HTTP2: true, HTTP2LargeBodyBytes: 0,
	})
	c.transport.TLSClientConfig.InsecureSkipVerify = true
	c.h1.TLSClientConfig.InsecureSkipVerify = true
	defer c.Close()

	ctx := context.Background()
	doPostBody(t, c, ctx, srv.URL, bytes.Repeat([]byte("x"), 8<<20))
	doPostBody(t, c, ctx, srv.URL, []byte("img"))
	if h2Count.Load() != 2 || h1Count.Load() != 0 {
		t.Fatalf("阈值 0 应全部走 h2: h2=%d h1=%d", h2Count.Load(), h1Count.Load())
	}
}

// TestHTTP2ThroughHTTPConnectProxy 是关键场景：中间隔着 HTTP CONNECT 代理
// 层（Clash 7890 就是这种），TLS 握手与 ALPN 仍是网关 <-> 上游端到端协商，
// h2 依然可用，且两个并发/连续请求共用同一条穿过代理的隧道连接。
func TestHTTP2ThroughHTTPConnectProxy(t *testing.T) {
	var proto2 atomic.Int32
	srv, accepts := startH2Backend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 {
			proto2.Add(1)
		}
		_, _ = io.WriteString(w, "ok")
	}))
	proxyAddr, _ := startConnectProxy(t, "", "")
	c := newHTTP2TestClient(proxyConfigFor(t, proxyAddr), true)
	defer c.Close()

	if got := doGetBody(t, c, srv.URL); got != "ok" {
		t.Fatalf("经代理请求返回 %q", got)
	}
	if got := doGetBody(t, c, srv.URL); got != "ok" {
		t.Fatalf("经代理第二次请求返回 %q", got)
	}
	if proto2.Load() != 2 {
		t.Fatalf("代理隧道内应协商出 HTTP/2, 实际 h2 请求数 %d", proto2.Load())
	}
	if accepts.Load() != 1 {
		t.Fatalf("两次请求应共用 1 条隧道连接, 上游实际收到 %d 条连接", accepts.Load())
	}
}

// TestHTTP2ResponseHeaderTimeoutEnforced 守住 TTFT 超时在 h2 下同样生效：
// ResponseHeaderTimeout 由 Transport 透传给内置 h2 实现，超时归类 ttft、
// 阶段是 response（连接已拿到），且不重试。
func TestHTTP2ResponseHeaderTimeoutEnforced(t *testing.T) {
	srv, _ := startH2Backend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	c := New(Config{
		ConnectTimeout: 2 * time.Second, TTFTimeout: 80 * time.Millisecond,
		IdleTimeout: 2 * time.Second, PoolIdle: 30 * time.Second,
		MaxIdlePerHost: 8, KeepAlive: true, BreakerThreshold: 0,
		RetryConn: 2, HTTP2: true,
	})
	c.transport.TLSClientConfig.InsecureSkipVerify = true
	defer c.Close()

	_, err := c.Do(context.Background(), "GET", srv.URL, nil, nil)
	if err == nil {
		t.Fatal("等响应头超时应该报错")
	}
	var re *RequestError
	if !errors.As(err, &re) {
		t.Fatalf("应返回 *RequestError, 得到 %T: %v", err, err)
	}
	if kind, ok := IsTimeout(err); !ok || kind != "ttft" {
		t.Fatalf("应归类为 ttft 超时: kind=%q ok=%v err=%v", kind, ok, err)
	}
	if !re.GotConn || re.Stage != "response" {
		t.Fatalf("h2 拿到连接后等响应头超时应记 GotConn=true / stage=response: %+v", re)
	}
	if re.Attempts != 1 {
		t.Fatalf("超时不该触发建连重试: attempts=%d", re.Attempts)
	}
	st := c.Stats(srv.URL)
	if st["requests"].(int64) != 1 || st["failures"].(int64) != 1 {
		t.Fatalf("超时请求应计 1 次 requests + 1 次 failures: requests=%v failures=%v",
			st["requests"], st["failures"])
	}
	timeouts := st["timeouts"].(map[string]int64)
	if timeouts["ttft"] != 1 {
		t.Fatalf("timeouts.ttft 应为 1, 得到 %v", timeouts)
	}
}

// TestHTTP2StreamIdleTimeoutEnforced 守住流内 idle 看门狗在 h2 流上同样生效：
// 上游发完第一块后停住，Read 阻塞到 idle 预算耗尽就按 ErrIdle 断开。
func TestHTTP2StreamIdleTimeoutEnforced(t *testing.T) {
	srv, _ := startH2Backend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: a\n\n")
		_ = http.NewResponseController(w).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	c := newHTTP2TestClient(config.ProxyConfig{}, true)
	defer c.Close()

	resp, err := c.Do(context.Background(), "GET", srv.URL, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	err = c.StreamCoalesced(resp.Body, 80*time.Millisecond, 0, nil, func(chunk []byte) error {
		got = append(got, string(chunk))
		return nil
	})
	_ = resp.Body.Close()
	if !errors.Is(err, ErrIdle) {
		t.Fatalf("应返回 ErrIdle, 得到 %v", err)
	}
	if len(got) != 1 || got[0] != "data: a\n\n" {
		t.Fatalf("超时前应收到第一块: %q", got)
	}
}

// TestHTTP2StreamAbortedSurfacesError 守住上游中途掐断流（h2 RST_STREAM）
// 必须作为错误冒出来，不能当成正常读完。
func TestHTTP2StreamAbortedSurfacesError(t *testing.T) {
	srv, _ := startH2Backend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "data: a\n\n")
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	}))
	c := newHTTP2TestClient(config.ProxyConfig{}, true)
	defer c.Close()

	resp, err := c.Do(context.Background(), "GET", srv.URL, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.ReadAll(resp.Body, time.Second)
	_ = resp.Body.Close()
	if err == nil {
		t.Fatal("上游中途掐断流式响应应报错, 不能当成正常结束")
	}
}

// TestHTTP2ReconnectsAfterConnectionLost 守住"连接被中间层掐断（节点切换 /
// 隧道空闲回收）后自动重建"：服务端把已建立的连接关掉，下一次请求应透明
// 地新建一条连接并成功。
func TestHTTP2ReconnectsAfterConnectionLost(t *testing.T) {
	var mu sync.Mutex
	var conns []net.Conn
	closedCh := make(chan struct{}, 1)
	accepts := &atomic.Int32{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	srv.EnableHTTP2 = true
	srv.Config.ConnState = func(c net.Conn, s http.ConnState) {
		switch s {
		case http.StateNew:
			accepts.Add(1)
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		case http.StateClosed:
			select {
			case closedCh <- struct{}{}:
			default:
			}
		}
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	c := newHTTP2TestClient(config.ProxyConfig{}, true)
	defer c.Close()
	doGetBody(t, c, srv.URL)

	mu.Lock()
	first := conns[0]
	mu.Unlock()
	_ = first.Close()
	select {
	case <-closedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("服务端连接没有进入 closed 状态")
	}

	// 不睡固定时间，轮询到下一次请求成功为止（上限 2 秒）：慢机器上客户端
	// 读循环还没感知到断连时可能先撞一次旧连接的错误，重试一次即可，避免
	// 测试偶然变红。
	deadline := time.Now().Add(2 * time.Second)
	for {
		resp, err := c.Do(context.Background(), "GET", srv.URL, nil, nil)
		if err == nil {
			body, rerr := c.ReadAll(resp.Body, time.Second)
			_ = resp.Body.Close()
			if rerr != nil {
				t.Fatalf("连接断掉后重建的请求读 body 失败: %v", rerr)
			}
			if string(body) != "ok" {
				t.Fatalf("连接断掉后应自动重建, 得到 %q", body)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("连接断掉后 2s 内没能重建: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := accepts.Load(); got != 2 {
		t.Fatalf("连接断掉后应新建 1 条连接, accepts=%d want 2", got)
	}
}

// TestHTTP2RetriesConnStageFailure 守住：开 HTTP/2 后建连阶段重试仍然有效 ——
// 首条代理隧道在 CONNECT 握手阶段被断开，重试换新隧道成功，并落在 HTTP/2 上。
func TestHTTP2RetriesConnStageFailure(t *testing.T) {
	var proto2 atomic.Int32
	srv, _ := startH2Backend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 {
			proto2.Add(1)
		}
		_, _ = io.WriteString(w, "pong")
	}))
	proxyAddr, accepts := startFlakyConnectProxy(t, 1)
	c := New(Config{
		Proxy:          proxyConfigFor(t, proxyAddr),
		ConnectTimeout: 3 * time.Second, TTFTimeout: 3 * time.Second,
		IdleTimeout: 2 * time.Second, PoolIdle: 30 * time.Second,
		MaxIdlePerHost: 8, KeepAlive: true, BreakerThreshold: 0,
		RetryConn: 2, HTTP2: true,
	})
	c.transport.TLSClientConfig.InsecureSkipVerify = true
	defer c.Close()

	resp, err := c.Do(context.Background(), "GET", srv.URL, nil, nil)
	if err != nil {
		t.Fatalf("建连阶段失败后应重试成功, 得到 %v", err)
	}
	body, rerr := c.ReadAll(resp.Body, time.Second)
	_ = resp.Body.Close()
	if rerr != nil || string(body) != "pong" {
		t.Fatalf("重试后响应不对: body=%q err=%v", body, rerr)
	}
	if resp.Attempts != 2 {
		t.Fatalf("Attempts = %d, 应为 2", resp.Attempts)
	}
	if proto2.Load() != 1 {
		t.Fatalf("重试成功后应协商出 HTTP/2, 实际 h2 请求数 %d", proto2.Load())
	}
	if got := accepts.Load(); got != 2 {
		t.Fatalf("应尝试 2 次建连, 实际 %d", got)
	}
	st := c.Stats(srv.URL)
	if st["retries"].(int64) != 1 || st["requests"].(int64) != 2 || st["failures"].(int64) != 0 {
		t.Fatalf("重试指标不对: retries=%v requests=%v failures=%v",
			st["retries"], st["requests"], st["failures"])
	}
}

// TestHTTP2DownstreamCancelNotCounted 守住：开 HTTP/2 后下游取消（客户端断开）
// 仍记 stage=canceled，不算上游失败、不计超时 —— 与 499 的处理保持一致。
func TestHTTP2DownstreamCancelNotCounted(t *testing.T) {
	reached := make(chan struct{})
	srv, _ := startH2Backend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(reached)
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	c := newHTTP2TestClient(config.ProxyConfig{}, true)
	defer c.Close()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := c.Do(ctx, "GET", srv.URL, nil, nil)
		errCh <- err
	}()
	select {
	case <-reached:
	case <-time.After(2 * time.Second):
		t.Fatal("上游没收到请求")
	}
	// h2 的 GotConn 回调发生在流发出之前，上游已收到就说明连接早拿到了。
	cancel()
	err := <-errCh
	if err == nil {
		t.Fatal("下游取消后应返回错误")
	}
	var re *RequestError
	if !errors.As(err, &re) || re.Stage != "canceled" {
		t.Fatalf("下游取消应记 stage=canceled: %+v", err)
	}
	st := c.Stats(srv.URL)
	if st["failures"].(int64) != 0 {
		t.Fatalf("下游取消不该计上游失败: failures=%v", st["failures"])
	}
	for k, v := range st["timeouts"].(map[string]int64) {
		if v != 0 {
			t.Fatalf("下游取消不该计超时: %s=%d", k, v)
		}
	}
}

// TestHTTP2TuningConfigWired 守住探活 / 写超时只按配置接到 http.Transport.HTTP2：
// HTTP2 关时不配置（避免意外启用 h2），开了才透传 SendPingTimeout /
// PingTimeout / WriteByteTimeout。
func TestHTTP2TuningConfigWired(t *testing.T) {
	base := Config{
		ConnectTimeout: time.Second, TTFTimeout: time.Second,
		IdleTimeout: time.Second, PoolIdle: time.Second,
		MaxIdlePerHost: 4, KeepAlive: true,
	}
	c := New(base)
	if c.transport.HTTP2 != nil {
		t.Fatal("HTTP2 关闭时不应配置 Transport.HTTP2")
	}
	c.Close()

	off := base
	off.HTTP2 = false
	off.HTTP2Ping = 40 * time.Second
	off.HTTP2PingTimeout = 10 * time.Second
	off.HTTP2WriteTimeout = 30 * time.Second
	c = New(off)
	if c.transport.HTTP2 != nil {
		t.Fatal("HTTP2 关闭时探活/写超时不应生效")
	}
	c.Close()

	on := base
	on.HTTP2 = true
	on.HTTP2Ping = 40 * time.Second
	on.HTTP2PingTimeout = 10 * time.Second
	on.HTTP2WriteTimeout = 30 * time.Second
	c = New(on)
	defer c.Close()
	h2 := c.transport.HTTP2
	if h2 == nil {
		t.Fatal("HTTP2 开启且配置了探活/写超时应写入 Transport.HTTP2")
	}
	if h2.SendPingTimeout != 40*time.Second || h2.PingTimeout != 10*time.Second || h2.WriteByteTimeout != 30*time.Second {
		t.Fatalf("探活/写超时未按配置透传: %+v", h2)
	}
}

// TestHTTP2PingKeepsHealthyConnection 守住探活对健康连接是透明的：空闲超过
// 多个 ping 周期后，连接仍被复用（不新建 TCP），请求正常完成。PING 帧由 h2
// 实现自动应答，不会打断流。
func TestHTTP2PingKeepsHealthyConnection(t *testing.T) {
	srv, accepts := startH2Backend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	c := New(Config{
		ConnectTimeout: 3 * time.Second, TTFTimeout: 3 * time.Second,
		IdleTimeout: 2 * time.Second, PoolIdle: 30 * time.Second,
		MaxIdlePerHost: 8, KeepAlive: true, BreakerThreshold: 0,
		HTTP2: true, HTTP2Ping: 60 * time.Millisecond, HTTP2PingTimeout: 2 * time.Second,
	})
	c.transport.TLSClientConfig.InsecureSkipVerify = true
	defer c.Close()

	if got := doGetBody(t, c, srv.URL); got != "ok" {
		t.Fatalf("首次请求返回 %q", got)
	}
	// 空闲 400ms 足以触发多次 PING 探活。
	time.Sleep(400 * time.Millisecond)
	if got := doGetBody(t, c, srv.URL); got != "ok" {
		t.Fatalf("探活后的请求返回 %q", got)
	}
	if got := accepts.Load(); got != 1 {
		t.Fatalf("探活不应导致重建连接, 服务端收到 %d 条连接", got)
	}
	st := c.Stats(srv.URL)
	if st["created"].(int64) != 1 || st["reused"].(int64) != 1 || st["failures"].(int64) != 0 {
		t.Fatalf("指标不对: created=%v reused=%v failures=%v", st["created"], st["reused"], st["failures"])
	}
}
