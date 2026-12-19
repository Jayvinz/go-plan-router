package upstream

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
)

// newHTTP3Transport 构造走 QUIC 的上游传输：
//   - http3.Transport 负责 QUIC 连接池与多路复用（同一 host 一条 QUIC 连接，
//     流级并发；不同流之间没有 TCP 队头阻塞，丢包只影响对应流）；
//   - quic.Config.HandshakeIdleTimeout 接 ConnectTimeout 作为建连（握手）超时；
//   - KeepAlivePeriod 每 10s 发一次 QUIC PING（协议层，不是 HTTP 请求），
//     跨思考间隔保持连接可用，不用反复握手；
//   - http3.Transport 没有 ResponseHeaderTimeout，这里包一层 h3HeaderTimeout
//     自己计时：等响应头超时就取消请求、归为 ttft（若连接还没拿到则归
//     connect），拿到响应头后立刻停表、不取消请求 ctx，流式 body 照常读。
func newHTTP3Transport(cfg Config, tlsCfg *tls.Config) (*http3.Transport, http.RoundTripper) {
	qc := &quic.Config{
		HandshakeIdleTimeout: cfg.ConnectTimeout,
		KeepAlivePeriod:      10 * time.Second,
	}
	tr := &http3.Transport{
		TLSClientConfig:    tlsCfg,
		QUICConfig:         qc,
		DisableCompression: true,
	}
	return tr, &h3HeaderTimeout{rt: tr, timeout: cfg.TTFTimeout}
}

// h3HeaderTimeout 给 HTTP/3 的“等响应头”阶段补上超时（对齐 h1/h2 的
// Transport.ResponseHeaderTimeout 语义）。
type h3HeaderTimeout struct {
	rt      http.RoundTripper
	timeout time.Duration
}

func (t *h3HeaderTimeout) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.timeout <= 0 {
		return t.rt.RoundTrip(req)
	}
	ctx, cancel := context.WithCancel(req.Context())
	var mu sync.Mutex
	gotHeaders, timedOut := false, false
	var timer *time.Timer
	// 等响应头的计时只在拿到 QUIC 连接（握手完成）后才开始，与 h1/h2 的
	// ResponseHeaderTimeout 一致：握手耗时由 UPSTREAM_TIMEOUT_CONNECT 单独
	// 限制，不挤占 TTFT 预算。WithClientTrace 会与 doOnce 已有的 trace 叠加。
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) {
			mu.Lock()
			if !gotHeaders && timer == nil {
				timer = time.AfterFunc(t.timeout, func() {
					mu.Lock()
					fire := !gotHeaders
					if fire {
						timedOut = true
					}
					mu.Unlock()
					if fire {
						cancel()
					}
				})
			}
			mu.Unlock()
		},
	})
	resp, err := t.rt.RoundTrip(req.WithContext(ctx))
	mu.Lock()
	gotHeaders = true
	wasTimedOut := timedOut
	if timer != nil {
		timer.Stop()
	}
	mu.Unlock()
	if wasTimedOut {
		// 计时器已经 cancel() 了请求 ctx，流可能已被中止；统一按等响应头超时
		// 上报，让 doOnce 归到 ttft（连接都没拿到时再转 connect）。
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if err == nil || errors.Is(err, context.Canceled) {
			return nil, fmt.Errorf("upstream response header timeout after %s: %w",
				t.timeout, context.DeadlineExceeded)
		}
		return nil, err
	}
	if err != nil || resp == nil {
		cancel()
	}
	// 成功拿到响应头时不要 cancel：http3 的请求 ctx 还管着响应流，提前取消会
	// 把正在读的 body 一起掐掉；它随父 ctx（下游请求结束）自然释放。
	return resp, err
}
