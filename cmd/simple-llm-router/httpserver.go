package main

import (
	"context"
	"net"
	"net/http"
	"time"

	"github.com/Jayvinz/simple-llm-router/internal/server"
)

// httpServer 薄薄一层: 把 net/http 的 Server 与已经绑定好的 listener 连起来。
//
// 为什么要自己包一层而不是 http.ListenAndServe: 端口探测与真正绑定必须是
// 同一个动作。先探测再交给 ListenAndServe 会在两者之间留一个窗口，而且
// 出错时拿不到我们准备好的那一堆"谁占着端口"的报告。
type httpServer struct {
	server   *server.Server
	listener net.Listener
	srv      *http.Server
}

// newHTTPServer 在启动 goroutine 之前就构造好 http.Server：serve() 与
// shutdown() 会并发访问它，延后赋值会有数据竞争，极短窗口内的停止还可能
// 让 shutdown 看到 nil、退化成直接关 listener。
func newHTTPServer(srv *server.Server, ln net.Listener) *httpServer {
	return &httpServer{
		server:   srv,
		listener: ln,
		srv: &http.Server{
			Handler: srv,
			// 只挡"连上却不发请求头"的连接；不设 ReadTimeout / WriteTimeout ——
			// 上传几十 MB 的图片请求体、以及持续几分钟的流式响应都是正常业务。
			ReadHeaderTimeout: 30 * time.Second,
			IdleTimeout:       120 * time.Second,
		},
	}
}

func (h *httpServer) serve() error {
	err := h.srv.Serve(h.listener)
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

func (h *httpServer) shutdown(d time.Duration) {
	if h.srv == nil {
		_ = h.listener.Close()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	if err := h.srv.Shutdown(ctx); err != nil {
		_ = h.srv.Close()
	}
}
