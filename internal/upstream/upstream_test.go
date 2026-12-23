package upstream

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jayvinz/simple-llm-router/internal/config"
)

func newTestClient(p config.ProxyConfig, open time.Duration) *Client {
	return New(Config{
		Proxy: p, ConnectTimeout: 3 * time.Second, TTFTimeout: 3 * time.Second,
		IdleTimeout: 2 * time.Second, PoolIdle: 30 * time.Second,
		MaxIdlePerHost: 8, KeepAlive: true, BreakerThreshold: 2,
		BreakerOpen: open,
	})
}

// startEchoBackend 起一个只会回 "pong" 的 HTTP 服务，用来验证"请求真的穿过了
// 代理隧道"。
func startEchoBackend(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "pong")
	}))
	t.Cleanup(srv.Close)
	return srv
}

// startSocks5 起一个最小 SOCKS5 服务端：只实现 no-auth 与 user/pass 两种认证、
// CONNECT 一种命令，成功后把两条 TCP 流对接。
func startSocks5(t *testing.T, user, pass string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go handleSocks(conn, user, pass)
		}
	}()
	return ln.Addr().String()
}

func handleSocks(conn net.Conn, user, pass string) {
	defer func() { _ = conn.Close() }()
	head := make([]byte, 2)
	if _, err := io.ReadFull(conn, head); err != nil {
		return
	}
	if head[0] != 0x05 {
		return
	}
	methods := make([]byte, int(head[1]))
	if _, err := io.ReadFull(conn, methods); err != nil {
		return
	}
	useAuth := false
	for _, m := range methods {
		if m == 0x02 {
			useAuth = true
		}
	}
	if user == "" && !useAuth {
		_, _ = conn.Write([]byte{0x05, 0x00})
	} else if user != "" && useAuth {
		_, _ = conn.Write([]byte{0x05, 0x02})
		// user/pass 子协商
		if _, err := io.ReadFull(conn, head); err != nil {
			return
		}
		ulen := int(head[1])
		ubuf := make([]byte, ulen)
		if _, err := io.ReadFull(conn, ubuf); err != nil {
			return
		}
		plenBuf := make([]byte, 1)
		if _, err := io.ReadFull(conn, plenBuf); err != nil {
			return
		}
		pbuf := make([]byte, int(plenBuf[0]))
		if _, err := io.ReadFull(conn, pbuf); err != nil {
			return
		}
		if string(ubuf) != user || string(pbuf) != pass {
			_, _ = conn.Write([]byte{0x01, 0x01})
			return
		}
		_, _ = conn.Write([]byte{0x01, 0x00})
	} else {
		_, _ = conn.Write([]byte{0x05, 0xFF})
		return
	}

	req := make([]byte, 4)
	if _, err := io.ReadFull(conn, req); err != nil {
		return
	}
	var host string
	switch req[3] {
	case 0x01:
		buf := make([]byte, 4)
		if _, err := io.ReadFull(conn, buf); err != nil {
			return
		}
		host = net.IP(buf).String()
	case 0x03:
		n := make([]byte, 1)
		if _, err := io.ReadFull(conn, n); err != nil {
			return
		}
		buf := make([]byte, int(n[0]))
		if _, err := io.ReadFull(conn, buf); err != nil {
			return
		}
		host = string(buf)
	case 0x04:
		buf := make([]byte, 16)
		if _, err := io.ReadFull(conn, buf); err != nil {
			return
		}
		host = net.IP(buf).String()
	default:
		return
	}
	portBuf := make([]byte, 2)
	if _, err := io.ReadFull(conn, portBuf); err != nil {
		return
	}
	port := binary.BigEndian.Uint16(portBuf)

	dst, err := net.Dial("tcp", net.JoinHostPort(host, fmt.Sprint(port)))
	if err != nil {
		_, _ = conn.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	defer func() { _ = dst.Close() }()
	_, _ = conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
	var once sync.Once
	pipe := func(a, b net.Conn) {
		_, _ = io.Copy(a, b)
		once.Do(func() { _ = a.Close(); _ = b.Close() })
	}
	go pipe(conn, dst)
	pipe(dst, conn)
}

// startConnectProxy 起一个最小 HTTP CONNECT 代理。
func startConnectProxy(t *testing.T, wantAuth string, failWith string) (string, *int32Counter) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	authSeen := &int32Counter{}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				br := bufio.NewReader(c)
				line, err := br.ReadString('\n')
				if err != nil {
					return
				}
				var target string
				if _, err := fmt.Sscanf(line, "CONNECT %s", &target); err != nil {
					return
				}
				if failWith != "" {
					_, _ = fmt.Fprintf(c, "HTTP/1.1 %s\r\n\r\n", failWith)
					return
				}
				// 读掉剩余头，检查 Proxy-Authorization
				for {
					h, err := br.ReadString('\n')
					if err != nil {
						return
					}
					if strings.TrimSpace(h) == "" {
						break
					}
					if strings.HasPrefix(strings.ToLower(h), "proxy-authorization:") {
						authSeen.set(1)
					}
				}
				if wantAuth != "" && authSeen.get() == 0 {
					_, _ = fmt.Fprint(c, "HTTP/1.1 407 Proxy Authentication Required\r\n\r\n")
					return
				}
				dst, err := net.Dial("tcp", target)
				if err != nil {
					_, _ = fmt.Fprint(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
					return
				}
				defer func() { _ = dst.Close() }()
				_, _ = fmt.Fprint(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
				go func() { _, _ = io.Copy(dst, br) }()
				_, _ = io.Copy(c, dst)
			}(conn)
		}
	}()
	return ln.Addr().String(), authSeen
}

type int32Counter struct {
	mu sync.Mutex
	v  int
}

func (c *int32Counter) set(v int) { c.mu.Lock(); c.v = v; c.mu.Unlock() }
func (c *int32Counter) get() int  { c.mu.Lock(); defer c.mu.Unlock(); return c.v }

func TestDirectRequest(t *testing.T) {
	backend := startEchoBackend(t)
	c := newTestClient(config.ProxyConfig{}, time.Second)
	defer c.Close()
	resp, err := c.Do(context.Background(), "GET", backend.URL, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := c.ReadAll(resp.Body, time.Second)
	if string(body) != "pong" {
		t.Fatalf("body = %q", body)
	}
}

func TestSOCKS5Tunnel(t *testing.T) {
	backend := startEchoBackend(t)
	addr := startSocks5(t, "", "")
	host, port, _ := net.SplitHostPort(addr)
	var p int
	_, _ = fmt.Sscanf(port, "%d", &p)

	c := newTestClient(config.ProxyConfig{Scheme: "socks5", Host: host,
		Port: p, IsSOCKS: true, Enabled: true}, time.Second)
	defer c.Close()
	resp, err := c.Do(context.Background(), "GET", backend.URL, nil, nil)
	if err != nil {
		t.Fatalf("SOCKS5 隧道失败: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := c.ReadAll(resp.Body, time.Second)
	if string(body) != "pong" {
		t.Fatalf("body = %q", body)
	}
}

func TestSOCKS5WithAuth(t *testing.T) {
	backend := startEchoBackend(t)
	addr := startSocks5(t, "user", "p@ss")
	host, port, _ := net.SplitHostPort(addr)
	var p int
	_, _ = fmt.Sscanf(port, "%d", &p)

	c := newTestClient(config.ProxyConfig{Scheme: "socks5", Host: host, Port: p,
		User: "user", Password: "p@ss", IsSOCKS: true, Enabled: true}, time.Second)
	defer c.Close()
	resp, err := c.Do(context.Background(), "GET", backend.URL, nil, nil)
	if err != nil {
		t.Fatalf("带认证的 SOCKS5 失败: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := c.ReadAll(resp.Body, time.Second)
	if string(body) != "pong" {
		t.Fatalf("body = %q", body)
	}
}

func TestSOCKS5WrongPasswordFails(t *testing.T) {
	backend := startEchoBackend(t)
	addr := startSocks5(t, "user", "right")
	host, port, _ := net.SplitHostPort(addr)
	var p int
	_, _ = fmt.Sscanf(port, "%d", &p)
	c := newTestClient(config.ProxyConfig{Scheme: "socks5", Host: host, Port: p,
		User: "user", Password: "wrong", IsSOCKS: true, Enabled: true}, time.Second)
	defer c.Close()
	if _, err := c.Do(context.Background(), "GET", backend.URL, nil, nil); err == nil {
		t.Fatal("密码错时应当失败")
	}
}

func TestHTTPConnectTunnel(t *testing.T) {
	backend := startEchoBackend(t)
	addr, authSeen := startConnectProxy(t, "basic", "")
	host, port, _ := net.SplitHostPort(addr)
	var p int
	_, _ = fmt.Sscanf(port, "%d", &p)

	c := newTestClient(config.ProxyConfig{Scheme: "http", Host: host, Port: p,
		User: "u", Password: "p", Enabled: true}, time.Second)
	defer c.Close()
	resp, err := c.Do(context.Background(), "GET", backend.URL, nil, nil)
	if err != nil {
		t.Fatalf("HTTP CONNECT 隧道失败: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := c.ReadAll(resp.Body, time.Second)
	if string(body) != "pong" {
		t.Fatalf("body = %q", body)
	}
	if authSeen.get() == 0 {
		t.Fatal("带凭据的 HTTP 代理必须收到 Proxy-Authorization")
	}
}

func TestHTTPConnectFailureSurfaces(t *testing.T) {
	backend := startEchoBackend(t)
	addr, _ := startConnectProxy(t, "", "502 Bad Gateway")
	host, port, _ := net.SplitHostPort(addr)
	var p int
	_, _ = fmt.Sscanf(port, "%d", &p)
	c := newTestClient(config.ProxyConfig{Scheme: "http", Host: host, Port: p,
		Enabled: true}, time.Second)
	defer c.Close()
	_, err := c.Do(context.Background(), "GET", backend.URL, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "CONNECT") {
		t.Fatalf("代理拒绝时应报 CONNECT 失败, 得到 %v", err)
	}
}

func TestDisabledProxyGoesDirect(t *testing.T) {
	backend := startEchoBackend(t)
	// 地址填了但 Enabled=false：必须直连，不能去连一个不存在的代理
	c := newTestClient(config.ProxyConfig{Host: "127.0.0.1", Port: 1,
		Enabled: false}, time.Second)
	defer c.Close()
	resp, err := c.Do(context.Background(), "GET", backend.URL, nil, nil)
	if err != nil {
		t.Fatalf("禁用代理后应直连: %v", err)
	}
	_ = resp.Body.Close()
}

func TestStreamIdleTimeout(t *testing.T) {
	pr, pw := io.Pipe()
	defer func() { _ = pr.Close() }()
	go func() {
		_, _ = pw.Write([]byte("data: a\n\n"))
		time.Sleep(300 * time.Millisecond)
		_, _ = pw.Write([]byte("data: b\n\n"))
	}()
	c := newTestClient(config.ProxyConfig{}, time.Second)
	var got []string
	err := c.StreamCoalesced(pr, 80*time.Millisecond, 0, nil, func(chunk []byte) error {
		got = append(got, string(chunk))
		return nil
	})
	if err != ErrIdle {
		t.Fatalf("应返回 ErrIdle, 得到 %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("超时前应已收到第一块, 得到 %d 块", len(got))
	}
}

func TestStreamForwardsAllChunks(t *testing.T) {
	pr, pw := io.Pipe()
	go func() {
		for i := 0; i < 3; i++ {
			_, _ = pw.Write([]byte(fmt.Sprintf("chunk%d", i)))
			time.Sleep(10 * time.Millisecond)
		}
		_ = pw.Close()
	}()
	c := newTestClient(config.ProxyConfig{}, time.Second)
	var sb strings.Builder
	if err := c.StreamCoalesced(pr, time.Second, 0, nil, func(chunk []byte) error {
		sb.Write(chunk)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if sb.String() != "chunk0chunk1chunk2" {
		t.Fatalf("拼起来 = %q", sb.String())
	}
}

func TestBreakerLifecycle(t *testing.T) {
	b := NewBreaker(2, 100*time.Millisecond)
	if ok, _ := b.Allow(); !ok {
		t.Fatal("closed 状态应放行")
	}
	b.RecordFailure()
	if ok, _ := b.Allow(); !ok {
		t.Fatal("未达阈值仍应放行")
	}
	b.RecordFailure()
	ok, wait := b.Allow()
	if ok {
		t.Fatal("达到阈值应熔断")
	}
	if wait <= 0 {
		t.Fatalf("熔断时应给出剩余冷却时间, 得到 %v", wait)
	}
	// 冷却到期 -> 半开，只放一个探测
	time.Sleep(120 * time.Millisecond)
	if ok, _ := b.Allow(); !ok {
		t.Fatal("冷却到期应放行一个探测请求")
	}
	if ok, _ := b.Allow(); ok {
		t.Fatal("探测在飞时其余请求应继续快速失败")
	}
	b.RecordSuccess()
	if st := b.State(); st["state"] != "closed" {
		t.Fatalf("探测成功后应关闭熔断: %v", st)
	}
	if ok, _ := b.Allow(); !ok {
		t.Fatal("恢复后应放行")
	}
}

func TestBreakerReleaseProbe(t *testing.T) {
	b := NewBreaker(1, 150*time.Millisecond)
	b.RecordFailure() // 达到阈值 -> open
	if ok, _ := b.Allow(); ok {
		t.Fatal("熔断期内不该放行")
	}
	time.Sleep(180 * time.Millisecond)
	if ok, _ := b.Allow(); !ok {
		t.Fatal("冷却到期应放行一个探测请求")
	}
	if ok, _ := b.Allow(); ok {
		t.Fatal("探测在飞时其余请求应被拒")
	}
	// 探测请求被下游取消：没有结论，退回探测名额，不能卡死在半开。
	b.ReleaseProbe()
	if ok, _ := b.Allow(); !ok {
		t.Fatal("ReleaseProbe 后应允许下一个请求继续探测")
	}
	if st := b.State(); st["state"] != "half_open" {
		t.Fatalf("放弃探测不该改变状态: %v", st)
	}
	b.RecordSuccess()
	if ok, _ := b.Allow(); !ok {
		t.Fatal("探测成功后应放行")
	}
}

func TestBreakerDisabled(t *testing.T) {
	b := NewBreaker(0, time.Second)
	for i := 0; i < 10; i++ {
		b.RecordFailure()
	}
	if ok, _ := b.Allow(); !ok {
		t.Fatal("threshold=0 表示显式关闭熔断，不该拦")
	}
}

func TestDoErrorCarriesConnDiagnostics(t *testing.T) {
	// 还没拿到连接就失败：指向一个没人监听的端口。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := ln.Addr().String()
	_ = ln.Close()
	c := newTestClient(config.ProxyConfig{}, time.Second)
	defer c.Close()
	_, err = c.Do(context.Background(), "GET", "http://"+dead+"/", nil, nil)
	var re *RequestError
	if !errors.As(err, &re) {
		t.Fatalf("应返回 *RequestError, 得到 %T %v", err, err)
	}
	if re.GotConn || re.Reused {
		t.Fatalf("建连失败不该标记拿到连接: %+v", re)
	}
	// Windows 计时器粒度较粗：本机端口拒绝常常 <1ms，ElapsedMs 可能正好是 0.0
	// （曾两次让 main 上的 windows-latest CI 偶发变红）。这里只要求非负，并确认
	// 阶段标签正确 —— 字段本身已由下面的超时段覆盖其非零场景。
	if re.ElapsedMs < 0 {
		t.Fatalf("耗时不该为负: %+v", re)
	}
	if re.Stage != "dial" {
		t.Fatalf("直连建连失败阶段应为 dial: %+v", re)
	}

	// 拿到了连接但等响应头超时：包一层 RequestError 后仍要被 IsTimeout 识别。
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-block:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(block); srv.Close() })
	fast := New(Config{ConnectTimeout: time.Second, TTFTimeout: 60 * time.Millisecond,
		IdleTimeout: time.Second, PoolIdle: 30 * time.Second, MaxIdlePerHost: 4,
		KeepAlive: true, BreakerThreshold: 0, BreakerOpen: time.Second})
	defer fast.Close()
	_, err = fast.Do(context.Background(), "GET", srv.URL, nil, nil)
	if kind, ok := IsTimeout(err); !ok || kind != "ttft" {
		t.Fatalf("等响应头超时应仍被 IsTimeout 识别为 ttft: %v", err)
	}
	if !errors.As(err, &re) || !re.GotConn {
		t.Fatalf("等响应头超时应标记已拿到连接: %+v", re)
	}
	if st := fast.Stats(srv.URL); st["failures"].(int64) < 1 {
		t.Fatalf("真实失败应计入 metrics.failures: %v", st)
	}

	// 下游取消不算上游失败，也不该累加失败数。
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c2 := newTestClient(config.ProxyConfig{}, time.Second)
	defer c2.Close()
	if _, err := c2.Do(ctx, "GET", srv.URL, nil, nil); err == nil {
		t.Fatal("已取消的 ctx 应失败")
	}
	if st := c2.Stats(srv.URL); st["failures"].(int64) != 0 {
		t.Fatalf("下游取消不该计入 metrics.failures: %v", st)
	}
}

func TestMetricsSnapshot(t *testing.T) {
	backend := startEchoBackend(t)
	c := newTestClient(config.ProxyConfig{}, time.Second)
	defer c.Close()
	for i := 0; i < 3; i++ {
		resp, err := c.Do(context.Background(), "GET", backend.URL, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = c.ReadAll(resp.Body, time.Second)
		_ = resp.Body.Close()
	}
	st := c.Stats(backend.URL)
	if st["requests"].(int64) != 3 {
		t.Fatalf("requests = %v", st["requests"])
	}
	// 后两次应当复用连接（连接池生效的直接证据）
	if st["reused"].(int64) < 1 {
		t.Fatalf("连接没有被复用: %v", st)
	}
	if _, ok := st["breaker"]; !ok {
		t.Fatal("stats 里必须带熔断状态（面板顶部要显示）")
	}
}

// TestConnectionReuse 守住"连续请求不重新建连"。弱网下每建一次连就要握一次
// 手，而握手是整条链路上最脆的一段，复用是这里最省命的优化。
func TestConnectionReuse(t *testing.T) {
	var accepts atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "pong")
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			accepts.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)

	c := newTestClient(config.ProxyConfig{}, time.Second)
	defer c.Close()
	for i := range 3 {
		resp, err := c.Do(context.Background(), "GET", srv.URL, nil, nil)
		if err != nil {
			t.Fatalf("第 %d 次: %v", i+1, err)
		}
		_, _ = c.ReadAll(resp.Body, time.Second)
		_ = resp.Body.Close()
	}
	if got := accepts.Load(); got != 1 {
		t.Fatalf("3 次请求建了 %d 条连接, 应该复用成 1 条", got)
	}
}

// TestTLSSessionResumed 守住"连接池空了之后重连也不做完整握手"。
//
// Go 的 Transport 默认不带 ClientSessionCache —— 不配的话，每条新连接都要走
// 完整握手（TLS 1.3 两个 RTT、1.2 也是两个）。实测同一个网关握手 0.5~5.9s，
// 比 TTFB 还长，弱网下这就是"看着像卡死"的主因。配上会话缓存后，重连可以命中
// 票据，只花 1 个 RTT。
//
// 断言方式：第一次握手不该 resume（没有票据），清空连接池后再来一次必须
// resume（票据已在缓存里）。
func TestTLSSessionResumed(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "pong")
	}))
	t.Cleanup(srv.Close)

	c := newTestClient(config.ProxyConfig{}, 3*time.Second)
	defer c.Close()

	var mu sync.Mutex
	var handshakes []bool
	c.transport.TLSClientConfig.InsecureSkipVerify = true
	c.transport.TLSClientConfig.VerifyConnection = func(cs tls.ConnectionState) error {
		mu.Lock()
		handshakes = append(handshakes, cs.DidResume)
		mu.Unlock()
		return nil
	}

	one := func() {
		t.Helper()
		resp, err := c.Do(context.Background(), "GET", srv.URL, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = c.ReadAll(resp.Body, time.Second)
		_ = resp.Body.Close()
	}

	one()
	// 强制新建连接：池里没有可复用连接时才需要握手，也就是真实"重新建连"场景。
	c.transport.CloseIdleConnections()
	one()

	mu.Lock()
	defer mu.Unlock()
	if len(handshakes) != 2 {
		t.Fatalf("握手 %d 次, 期望 2 次: %v", len(handshakes), handshakes)
	}
	if handshakes[0] {
		t.Fatalf("首次握手不该是 resume")
	}
	if !handshakes[1] {
		t.Fatalf("重连没命中会话票据 (DidResume=false), 说明 TLS 会话缓存没生效")
	}
}

type chunkSeqReader struct {
	chunks [][]byte
}

func (r *chunkSeqReader) Read(p []byte) (int, error) {
	if len(r.chunks) == 0 {
		return 0, io.EOF
	}
	c := r.chunks[0]
	r.chunks = r.chunks[1:]
	return copy(p, c), nil
}

func finishDoneClassifier(chunk []byte) (bool, bool) {
	s := string(chunk)
	return strings.Contains(s, "finish"), strings.Contains(s, "[DONE]")
}

func TestStreamCoalescedMergesFinishWithDone(t *testing.T) {
	var c Client
	r := &chunkSeqReader{chunks: [][]byte{
		[]byte("data: chunk\n\n"),
		[]byte("data: finish\n\n"),
		[]byte("data: [DONE]\n\n"),
	}}
	var got []string
	err := c.StreamCoalesced(r, time.Second, 200*time.Millisecond,
		finishDoneClassifier, func(chunk []byte) error {
			got = append(got, string(chunk))
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "data: chunk\n\n" ||
		got[1] != "data: finish\n\ndata: [DONE]\n\n" {
		t.Fatalf("终止帧与结束标记应合并成一次回调, got=%q", got)
	}
}

func TestStreamCoalescedFinishAndDoneSameChunkNotHeld(t *testing.T) {
	var c Client
	r := &chunkSeqReader{chunks: [][]byte{
		[]byte("data: finish\n\ndata: [DONE]\n\n"),
	}}
	var got int
	err := c.StreamCoalesced(r, time.Second, 200*time.Millisecond,
		finishDoneClassifier, func(chunk []byte) error {
			got++
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if got != 1 {
		t.Fatalf("同一块里已带 [DONE] 不该再扣留, 回调 %d 次", got)
	}
}

func TestStreamCoalescedGraceReleasesHeldChunk(t *testing.T) {
	var c Client
	pr, pw := io.Pipe()
	var mu sync.Mutex
	var got []string
	done := make(chan error, 1)
	go func() {
		done <- c.StreamCoalesced(pr, time.Second, 60*time.Millisecond,
			finishDoneClassifier, func(chunk []byte) error {
				mu.Lock()
				got = append(got, string(chunk))
				mu.Unlock()
				return nil
			})
	}()
	if _, err := pw.Write([]byte("data: finish\n\n")); err != nil {
		t.Fatal(err)
	}
	// 超过 grace 还没等到下一块：必须把已攒的块放出去，不能无限扣住尾帧。
	deadline := time.Now().Add(300 * time.Millisecond)
	for {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("grace 到期后仍没放行被扣留的终止帧")
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	first := got[0]
	mu.Unlock()
	if first != "data: finish\n\n" {
		t.Fatalf("grace 放行内容不对: %q", first)
	}
	_, _ = pw.Write([]byte("data: [DONE]\n\n"))
	_ = pw.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 || got[1] != "data: [DONE]\n\n" {
		t.Fatalf("后续块应正常下发, got=%q", got)
	}
}

// startFlakyConnectProxy 起一个最小 HTTP 代理：前 dropFirst 条 TCP 连接读完
// CONNECT 请求行后直接断开（客户端在代理握手阶段拿到 EOF，模拟节点/代理抖动），
// 之后的连接正常建立隧道转发。
func startFlakyConnectProxy(t *testing.T, dropFirst int32) (string, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var accepts atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				n := accepts.Add(1)
				br := bufio.NewReader(c)
				line, err := br.ReadString('\n')
				if err != nil {
					return
				}
				var target string
				if _, err := fmt.Sscanf(line, "CONNECT %s", &target); err != nil {
					return
				}
				for {
					h, err := br.ReadString('\n')
					if err != nil {
						return
					}
					if strings.TrimSpace(h) == "" {
						break
					}
				}
				if n <= dropFirst {
					return // 直接断开：客户端在 CONNECT 握手阶段看到 EOF
				}
				dst, err := net.Dial("tcp", target)
				if err != nil {
					_, _ = fmt.Fprint(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
					return
				}
				defer func() { _ = dst.Close() }()
				_, _ = fmt.Fprint(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
				go func() { _, _ = io.Copy(dst, br) }()
				_, _ = io.Copy(c, dst)
			}(conn)
		}
	}()
	return ln.Addr().String(), &accepts
}

func flakyProxyClient(t *testing.T, addr string, retries int) *Client {
	t.Helper()
	host, port, _ := net.SplitHostPort(addr)
	var p int
	_, _ = fmt.Sscanf(port, "%d", &p)
	c := New(Config{
		Proxy:            config.ProxyConfig{Scheme: "http", Host: host, Port: p, Enabled: true},
		ConnectTimeout:   3 * time.Second,
		TTFTimeout:       3 * time.Second,
		IdleTimeout:      2 * time.Second,
		PoolIdle:         30 * time.Second,
		MaxIdlePerHost:   8,
		KeepAlive:        true,
		BreakerThreshold: 2,
		BreakerOpen:      time.Second,
		RetryConn:        retries,
	})
	t.Cleanup(c.Close)
	return c
}

// TestDoRetriesConnStageFailure 守住：建连阶段失败（请求字节未发出）会重试，
// 并且重试成功后对调用方就是一次正常成功。
func TestDoRetriesConnStageFailure(t *testing.T) {
	backend := startEchoBackend(t)
	addr, accepts := startFlakyConnectProxy(t, 1)
	c := flakyProxyClient(t, addr, 2)

	resp, err := c.Do(context.Background(), "GET", backend.URL, nil, nil)
	if err != nil {
		t.Fatalf("建连阶段失败后应重试成功, 得到 %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := c.ReadAll(resp.Body, time.Second)
	if string(body) != "pong" {
		t.Fatalf("body = %q", body)
	}
	if got := accepts.Load(); got != 2 {
		t.Fatalf("应尝试 2 次建连, 实际 %d", got)
	}
	if resp.Attempts != 2 {
		t.Fatalf("Attempts = %d, 应为 2", resp.Attempts)
	}
	st := c.Stats("")
	if st["retries"].(int64) != 1 || st["requests"].(int64) != 2 {
		t.Fatalf("重试指标不对: retries=%v requests=%v", st["retries"], st["requests"])
	}
	// 重试成功算成功请求：不计失败、失败率 0
	if st["failures"].(int64) != 0 || st["failure_rate"].(float64) != 0 {
		t.Fatalf("重试成功不该计失败: failures=%v failure_rate=%v", st["failures"], st["failure_rate"])
	}
}

// TestDoConnRetryExhaustedReportsStage 守住：重试用尽后仍返回错误，且诊断
// 能标出失败阶段（proxy_connect）与总尝试次数。
func TestDoConnRetryExhaustedReportsStage(t *testing.T) {
	backend := startEchoBackend(t)
	addr, accepts := startFlakyConnectProxy(t, 99)
	c := flakyProxyClient(t, addr, 2)

	_, err := c.Do(context.Background(), "GET", backend.URL, nil, nil)
	if err == nil {
		t.Fatal("代理一直断开时应当失败")
	}
	var re *RequestError
	if !errors.As(err, &re) {
		t.Fatalf("应返回 *RequestError, 得到 %T %v", err, err)
	}
	if re.GotConn || re.Stage != "proxy_connect" {
		t.Fatalf("阶段应为 proxy_connect 且尚未拿到连接: %+v", re)
	}
	if re.Attempts != 3 {
		t.Fatalf("Attempts = %d, 应为 3（1 次 + 2 次重试）", re.Attempts)
	}
	if got := accepts.Load(); got != 3 {
		t.Fatalf("应尝试 3 次建连, 实际 %d", got)
	}
	// failures 按请求计：3 次尝试、2 次重试 = 1 个逻辑请求，最终失败记 1 次；
	// failure_rate 的分母是逻辑请求数（requests - retries）。
	st := c.Stats("")
	if st["retries"].(int64) != 2 || st["requests"].(int64) != 3 || st["failures"].(int64) != 1 {
		t.Fatalf("失败重试的指标不对: %v", st)
	}
	if st["failure_rate"].(float64) != 1 {
		t.Fatalf("failure_rate = %v, 应为 1（1 个请求最终失败）", st["failure_rate"])
	}
}

// TestDoDoesNotRetryAfterConnEstablished 守住：拿到连接之后的失败不重试 ——
// 那时请求字节已经可能发出去，重试会有重复生成/重复计费的风险。
func TestDoDoesNotRetryAfterConnEstablished(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close() // 读完请求后直接断掉，客户端等响应头时 EOF
			}
		}
	}))
	t.Cleanup(srv.Close)
	c := New(Config{
		ConnectTimeout: 3 * time.Second, TTFTimeout: 3 * time.Second,
		IdleTimeout: 2 * time.Second, PoolIdle: 30 * time.Second,
		MaxIdlePerHost: 8, KeepAlive: true, BreakerThreshold: 2,
		BreakerOpen: time.Second, RetryConn: 2,
	})
	defer c.Close()

	_, err := c.Do(context.Background(), "GET", srv.URL, nil, nil)
	if err == nil {
		t.Fatal("对端断连时应当失败")
	}
	var re *RequestError
	if !errors.As(err, &re) || !re.GotConn || re.Stage != "response" || re.Attempts != 1 {
		t.Fatalf("拿到连接后失败不该重试: %+v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("上游只该被请求 1 次, 实际 %d", hits.Load())
	}
}

// TestDoDoesNotRetryTimeouts 守住：超时不重试（已等完一整个超时预算，再等会
// 把下游拖得更久），且建连阶段超时归为 connect。
func TestDoDoesNotRetryTimeouts(t *testing.T) {
	block := make(chan struct{})
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case <-block:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(block); srv.Close() })
	c := New(Config{
		ConnectTimeout: time.Second, TTFTimeout: 60 * time.Millisecond,
		IdleTimeout: time.Second, PoolIdle: 30 * time.Second,
		MaxIdlePerHost: 4, KeepAlive: true, BreakerThreshold: 2,
		BreakerOpen: time.Second, RetryConn: 2,
	})
	defer c.Close()

	_, err := c.Do(context.Background(), "GET", srv.URL, nil, nil)
	if kind, ok := IsTimeout(err); !ok || kind != "ttft" {
		t.Fatalf("等响应头超时应被识别为 ttft: %v", err)
	}
	var re *RequestError
	if !errors.As(err, &re) || re.Attempts != 1 {
		t.Fatalf("超时不该重试: %+v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("上游只该被请求 1 次, 实际 %d", hits.Load())
	}
	if st := c.Stats(""); st["retries"].(int64) != 0 {
		t.Fatalf("超时不该产生重试计数: %v", st)
	}
}

func TestRetryableConnFailure(t *testing.T) {
	if !retryableConnFailure(&RequestError{Err: io.EOF}) {
		t.Fatal("没拿到连接的 EOF 应可重试")
	}
	if retryableConnFailure(&RequestError{Err: io.EOF, GotConn: true}) {
		t.Fatal("拿到连接后的 EOF 不该重试")
	}
	if retryableConnFailure(&RequestError{Err: &TimeoutError{Kind: "connect", Err: io.EOF}}) {
		t.Fatal("超时不该重试")
	}
	if retryableConnFailure(&RequestError{Err: context.Canceled}) {
		t.Fatal("下游取消不该重试")
	}
	if retryableConnFailure(&RequestError{Err: context.DeadlineExceeded}) {
		t.Fatal("下游 ctx 到期不该重试")
	}
}

// TestDoDownstreamDeadlineNotCounted 守住：下游给请求设的 deadline 到期
// （不是上游超时）既不计超时次数也不计失败，而且要立刻收手、不重试。
func TestDoDownstreamDeadlineNotCounted(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-block:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(block); srv.Close() })
	c := New(Config{
		ConnectTimeout: 3 * time.Second, TTFTimeout: 3 * time.Second,
		IdleTimeout: 2 * time.Second, PoolIdle: 30 * time.Second,
		MaxIdlePerHost: 8, KeepAlive: true, BreakerThreshold: 2,
		BreakerOpen: time.Second, RetryConn: 2,
	})
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	_, err := c.Do(ctx, "GET", srv.URL, nil, nil)
	if err == nil {
		t.Fatal("下游 deadline 到期时应当失败")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("错误链里应保留 DeadlineExceeded: %v", err)
	}
	var re *RequestError
	if !errors.As(err, &re) || re.Attempts != 1 || re.Stage != "canceled" {
		t.Fatalf("下游 deadline 到期不该重试, 阶段应为 canceled: %+v", re)
	}
	st := c.Stats("")
	if st["failures"].(int64) != 0 || st["retries"].(int64) != 0 || st["requests"].(int64) != 1 {
		t.Fatalf("下游 deadline 到期不该计失败/重试: %v", st)
	}
	tm := st["timeouts"].(map[string]int64)
	for k, v := range tm {
		if v != 0 {
			t.Fatalf("下游 deadline 到期不该计入超时计数 %s=%d: %v", k, v, tm)
		}
	}
}

// TestHTTPConnectPreservesBufferedBytes 守住：CONNECT 响应之后紧跟到达的字节
// 不能被 bufio 预读吞掉 —— 要原样出现在返回连接的读端。
func TestHTTPConnectPreservesBufferedBytes(t *testing.T) {
	const payload = "EARLY-PAYLOAD"
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		// 一次 write 把 200 响应和紧随其后的字节一起发出去，确保客户端一次
		// 读到全部内容、bufio 会把 payload 预读进缓冲。
		_, _ = c.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n" + payload))
		time.Sleep(200 * time.Millisecond)
	}()

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	// 先写请求，再读响应，和真实握手顺序一致。
	wrapped, err := httpConnect(conn, "example.com:443", config.ProxyConfig{}, time.Second)
	if err != nil {
		t.Fatalf("httpConnect: %v", err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(wrapped, got); err != nil {
		t.Fatalf("读预读字节: %v", err)
	}
	if string(got) != payload {
		t.Fatalf("读到的字节 = %q, 应为 %q", got, payload)
	}
}
