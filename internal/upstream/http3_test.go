package upstream

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"

	"github.com/Jayvinz/simple-llm-router/internal/config"
)

// newHTTP3TestClient 造一个开启 HTTP/3 的客户端（无代理）。测试后端用的是
// httptest 的自签证书，所以需要 insecure —— 必须在首次请求之前改：h3 传输与
// h1/h2 传输共用同一个 TLS 配置对象，http3.Transport 在拨号时才 Clone 它。
func newHTTP3TestClient() *Client {
	c := New(Config{
		ConnectTimeout: 3 * time.Second, TTFTimeout: 3 * time.Second,
		IdleTimeout: 2 * time.Second, PoolIdle: 30 * time.Second,
		MaxIdlePerHost: 8, KeepAlive: true, BreakerThreshold: 0,
		HTTP3: true,
	})
	c.transport.TLSClientConfig.InsecureSkipVerify = true
	return c
}

// startH3Backend 起一个 HTTP/3（QUIC）后端，并统计服务端新建了多少条 QUIC
// 连接（用 ConnContext 计数）—— 多路复用是否生效，看这个数就知道。
func startH3Backend(t *testing.T, h http.Handler) (string, *atomic.Int32) {
	t.Helper()
	// 借 httptest 生成一张带 127.0.0.1 SAN 的自签证书。
	certSrv := httptest.NewUnstartedServer(nil)
	certSrv.StartTLS()
	cert := certSrv.TLS.Certificates[0]
	certSrv.Close()

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听 UDP 失败: %v", err)
	}
	accepts := &atomic.Int32{}
	srv := &http3.Server{
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}},
		Handler:   h,
		ConnContext: func(ctx context.Context, _ *quic.Conn) context.Context {
			accepts.Add(1)
			return ctx
		},
	}
	go func() { _ = srv.Serve(pc) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = pc.Close()
	})
	return "https://" + pc.LocalAddr().String(), accepts
}

// TestHTTP3MultiplexesOnOneConnection 守住 HTTP/3 的核心行为：同一上游的并发
// 请求共用一条 QUIC 连接（流级多路复用），响应确实是 HTTP/3，且 5 个请求的
// 池指标口径仍是 1 个 created + 4 个 reused。
func TestHTTP3MultiplexesOnOneConnection(t *testing.T) {
	var proto3, protoOther, inFlight, maxInFlight atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 3 {
			proto3.Add(1)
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
		time.Sleep(40 * time.Millisecond)
		_, _ = io.WriteString(w, "ok")
	})
	base, accepts := startH3Backend(t, handler)
	c := newHTTP3TestClient()
	defer c.Close()
	if c.h3 == nil {
		t.Fatal("HTTP3 开启且无代理时应创建 h3 传输")
	}
	url := base + "/v1/chat/completions"

	if got := doGetBody(t, c, url); got != "ok" {
		t.Fatalf("首次请求返回 %q", got)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := c.Do(context.Background(), "GET", url, nil, nil)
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
	if proto3.Load() != 5 || protoOther.Load() != 0 {
		t.Fatalf("5 个请求应全部走 HTTP/3: h3=%d 其他=%d", proto3.Load(), protoOther.Load())
	}
	if got := accepts.Load(); got != 1 {
		t.Fatalf("5 个请求应共用 1 条 QUIC 连接, 实际建了 %d 条", got)
	}
	if maxInFlight.Load() < 2 {
		t.Fatal("并发请求没有在服务端重叠, 无法证明多路复用")
	}
	st := c.Stats(url)
	if st["created"].(int64) != 1 || st["reused"].(int64) != 4 || st["requests"].(int64) != 5 {
		t.Fatalf("指标不对: created=%v reused=%v requests=%v",
			st["created"], st["reused"], st["requests"])
	}
	if st["failures"].(int64) != 0 {
		t.Fatalf("failures = %v, want 0", st["failures"])
	}
}

// TestHTTP3IgnoredWithProxyOrDisabled 守住开关边界：HTTP3 关不创建；配置了
// 上游代理时即使 HTTP3=true 也回落 h1/h2 传输（UDP 过不了 CONNECT 隧道）。
func TestHTTP3IgnoredWithProxyOrDisabled(t *testing.T) {
	c := New(Config{ConnectTimeout: time.Second, TTFTimeout: time.Second,
		IdleTimeout: time.Second, PoolIdle: time.Second, MaxIdlePerHost: 4, KeepAlive: true})
	if c.h3 != nil {
		t.Fatal("HTTP3 关闭时不应创建 h3 传输")
	}
	c.Close()

	c = New(Config{ConnectTimeout: time.Second, TTFTimeout: time.Second,
		IdleTimeout: time.Second, PoolIdle: time.Second, MaxIdlePerHost: 4, KeepAlive: true,
		HTTP3: true, Proxy: config.ProxyConfig{Scheme: "http", Enabled: true, Host: "127.0.0.1", Port: 7890}})
	if c.h3 != nil {
		t.Fatal("配置了上游代理时 HTTP3 必须被忽略")
	}
	if c.http.Transport != c.transport {
		t.Fatal("忽略 HTTP3 后应仍用 h1/h2 的 Transport")
	}
	c.Close()
}

// TestHTTP3StreamingWorks 守住流式响应在 h3 下可用：分块写出能被逐块收到，
// 整段内容完整，不被误当成非流式。
func TestHTTP3StreamingWorks(t *testing.T) {
	base, _ := startH3Backend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, s := range []string{"data: a\n\n", "data: b\n\n", "data: [DONE]\n\n"} {
			_, _ = io.WriteString(w, s)
			_ = http.NewResponseController(w).Flush()
			time.Sleep(15 * time.Millisecond)
		}
	}))
	c := newHTTP3TestClient()
	defer c.Close()

	resp, err := c.Do(context.Background(), "GET", base+"/stream", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	streamErr := c.StreamCoalesced(resp.Body, 2*time.Second, 0, nil, func(chunk []byte) error {
		got = append(got, string(chunk))
		return nil
	})
	_ = resp.Body.Close()
	if streamErr != nil {
		t.Fatalf("Stream: %v", streamErr)
	}
	if len(got) < 3 {
		t.Fatalf("应至少收到 3 块, 得到 %q", got)
	}
	if got[0] != "data: a\n\n" || got[1] != "data: b\n\n" || got[2] != "data: [DONE]\n\n" {
		t.Fatalf("流式内容不对拍: %q", got)
	}
}

// TestHTTP3StreamIdleTimeoutEnforced 守住流式读取的 idle 看门狗在 h3 下照常
// 生效（与传输层无关）：上游吐了一块后停住，Stream 应按 ErrIdle 结束。
func TestHTTP3StreamIdleTimeoutEnforced(t *testing.T) {
	base, _ := startH3Backend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: a\n\n")
		_ = http.NewResponseController(w).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	c := newHTTP3TestClient()
	defer c.Close()

	resp, err := c.Do(context.Background(), "GET", base+"/idle", nil, nil)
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

// TestHTTP3ResponseHeaderTimeoutEnforced 守住 h3 的 TTFT 超时：http3.Transport
// 本身没有 ResponseHeaderTimeout，靠 h3HeaderTimeout 包装层补上。超时应归
// ttft、阶段 response（连接已拿到）、不重试，且指标只记一次失败。
func TestHTTP3ResponseHeaderTimeoutEnforced(t *testing.T) {
	base, _ := startH3Backend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(800 * time.Millisecond):
		}
		_, _ = io.WriteString(w, "late")
	}))
	c := New(Config{
		ConnectTimeout: 2 * time.Second, TTFTimeout: 120 * time.Millisecond,
		IdleTimeout: time.Second, PoolIdle: 30 * time.Second,
		MaxIdlePerHost: 4, KeepAlive: true, BreakerThreshold: 0,
		RetryConn: 2, HTTP3: true,
	})
	c.transport.TLSClientConfig.InsecureSkipVerify = true
	defer c.Close()

	_, err := c.Do(context.Background(), "GET", base+"/slow", nil, nil)
	if err == nil {
		t.Fatal("等响应头超时应该报错")
	}
	kind, ok := IsTimeout(err)
	if !ok || kind != "ttft" {
		t.Fatalf("应归类为 ttft 超时, 得到 kind=%q ok=%v err=%v", kind, ok, err)
	}
	var re *RequestError
	if !errors.As(err, &re) {
		t.Fatalf("应返回 RequestError: %T", err)
	}
	if !re.GotConn || re.Stage != "response" {
		t.Fatalf("连接已建立, 阶段应为 response: GotConn=%v Stage=%q", re.GotConn, re.Stage)
	}
	if re.Attempts != 1 {
		t.Fatalf("拿到连接后的超时不应重试, Attempts=%d", re.Attempts)
	}
	st := c.Stats(base + "/slow")
	if st["failures"].(int64) != 1 || st["requests"].(int64) != 1 || st["retries"].(int64) != 0 {
		t.Fatalf("指标不对: failures=%v requests=%v retries=%v",
			st["failures"], st["requests"], st["retries"])
	}
}

// TestHTTP3HandshakeTimeoutClassifiedConnect 守住 QUIC 握手失败（UDP 对端不回
// 任何包）：归为 connect 超时、阶段 quic、不计重试、失败按请求只记一次。
func TestHTTP3HandshakeTimeoutClassifiedConnect(t *testing.T) {
	// 一个只收不回的 UDP socket：QUIC 握手包被黑洞，必等到 HandshakeIdleTimeout。
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	go func() {
		buf := make([]byte, 1500)
		for {
			if _, _, err := pc.ReadFrom(buf); err != nil {
				return
			}
		}
	}()
	c := New(Config{
		ConnectTimeout: 200 * time.Millisecond, TTFTimeout: 2 * time.Second,
		IdleTimeout: time.Second, PoolIdle: 30 * time.Second,
		MaxIdlePerHost: 4, KeepAlive: true, BreakerThreshold: 0,
		RetryConn: 2, HTTP3: true,
	})
	c.transport.TLSClientConfig.InsecureSkipVerify = true
	defer c.Close()

	url := "https://" + pc.LocalAddr().String() + "/x"
	_, err = c.Do(context.Background(), "GET", url, nil, nil)
	if err == nil {
		t.Fatal("握手超时应该报错")
	}
	kind, ok := IsTimeout(err)
	if !ok || kind != "connect" {
		t.Fatalf("应归类为 connect 超时, 得到 kind=%q ok=%v err=%v", kind, ok, err)
	}
	var re *RequestError
	if !errors.As(err, &re) {
		t.Fatalf("应返回 RequestError: %T", err)
	}
	if re.GotConn || re.Stage != "quic" {
		t.Fatalf("握手未完成应标 GotConn=false Stage=quic: GotConn=%v Stage=%q", re.GotConn, re.Stage)
	}
	if re.Attempts != 1 {
		t.Fatalf("超时不重试, Attempts=%d", re.Attempts)
	}
	st := c.Stats(url)
	if st["failures"].(int64) != 1 || st["requests"].(int64) != 1 || st["retries"].(int64) != 0 {
		t.Fatalf("指标不对: failures=%v requests=%v retries=%v",
			st["failures"], st["requests"], st["retries"])
	}
}

// TestHTTP3ColdStartBurstCountsOneCreated 守住 HTTP/3 冷启动并发的连接指标
// 口径：全新客户端上 4 个并发请求只建 1 条 QUIC 连接，且只记 1 个 created，
// 其余 3 个虽然拿到的 GotConn.Reused=false（都等在同一次握手上），但只有
// 真正发起握手的那个收到过 ConnectStart/TLSHandshakeStart，按 reused 记。
func TestHTTP3ColdStartBurstCountsOneCreated(t *testing.T) {
	base, accepts := startH3Backend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(30 * time.Millisecond)
		_, _ = io.WriteString(w, "ok")
	}))
	c := newHTTP3TestClient()
	defer c.Close()
	url := base + "/v1/chat/completions"

	const n = 4
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			resp, err := c.Do(context.Background(), "GET", url, nil, nil)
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
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("并发请求失败: %v", err)
	}
	if got := accepts.Load(); got != 1 {
		t.Fatalf("4 个并发请求应共用 1 条 QUIC 连接, 实际建了 %d 条", got)
	}
	st := c.Stats(url)
	if st["created"].(int64) != 1 || st["reused"].(int64) != n-1 || st["requests"].(int64) != n {
		t.Fatalf("冷启动并发指标不对: created=%v reused=%v requests=%v (want 1/%d/%d)",
			st["created"], st["reused"], st["requests"], n-1, n)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestH3HeaderTimeoutStartsAfterConn 守住等响应头的计时从拿到连接后才开始：
// 慢握手耗时不应挤占 TTFT 预算（与 h1/h2 的 ResponseHeaderTimeout 对齐）。
func TestH3HeaderTimeoutStartsAfterConn(t *testing.T) {
	rt := &h3HeaderTimeout{
		timeout: 100 * time.Millisecond,
		rt: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			// 模拟慢握手：拿到连接前先耗 150ms（已超过 timeout），期间不计时。
			time.Sleep(150 * time.Millisecond)
			if tr := httptrace.ContextClientTrace(r.Context()); tr != nil && tr.GotConn != nil {
				tr.GotConn(httptrace.GotConnInfo{})
			}
			// 拿到连接后 40ms 返回响应头，在 TTFT 预算内。
			time.Sleep(40 * time.Millisecond)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("ok"))}, nil
		}),
	}
	req, _ := http.NewRequest("GET", "https://example.test/", nil)
	start := time.Now()
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("握手耗时不应计入 TTFT: %v", err)
	}
	_ = resp.Body.Close()
	if d := time.Since(start); d < 190*time.Millisecond {
		t.Fatalf("测试桩应耗时 >=190ms, 实际 %v", d)
	}
}

// TestH3HeaderTimeoutFiresAfterConn 守住计时确实在拿到连接后启动并生效：
// 拿到连接后上游迟迟不给响应头，按等响应头超时（DeadlineExceeded）报错。
func TestH3HeaderTimeoutFiresAfterConn(t *testing.T) {
	rt := &h3HeaderTimeout{
		timeout: 80 * time.Millisecond,
		rt: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if tr := httptrace.ContextClientTrace(r.Context()); tr != nil && tr.GotConn != nil {
				tr.GotConn(httptrace.GotConnInfo{})
			}
			<-r.Context().Done()
			return nil, r.Context().Err()
		}),
	}
	req, _ := http.NewRequest("GET", "https://example.test/", nil)
	start := time.Now()
	_, err := rt.RoundTrip(req)
	if err == nil {
		t.Fatal("拿到连接后等响应头超时应报错")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("应归为等响应头超时 (DeadlineExceeded), 得到 %v", err)
	}
	if d := time.Since(start); d < 60*time.Millisecond || d > 2*time.Second {
		t.Fatalf("超时耗时异常: %v", d)
	}
}
