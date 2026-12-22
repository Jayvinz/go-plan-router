package main

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Jayvinz/simple-llm-router/internal/mockupstream"
)

// mockMain 起一个假上游：四套协议的原生端点、流式与非流式、可注入延迟与故障。
//
// 存在的意义是"不花额度做开发"：改代理逻辑、调面板、压测、复现缓存问题时，
// 不必每次都打真上游。
func mockMain(args []string) int {
	fs := flag.NewFlagSet("mock", flag.ExitOnError)
	addr := fs.String("addr", "127.0.0.1:45999", "监听地址")
	cached := fs.Int("cached", 900, "回给下游的缓存命中 token 数")
	output := fs.Int("output", 7, "生成的 token 数 (只影响 usage)")
	ttft := fs.Duration("ttft-delay", 0, "首字前的延迟, 用来测首字超时 (如 2s)")
	chunk := fs.Duration("chunk-delay", 0, "流内每块之间的间隔, 用来测 idle 超时")
	status := fs.Int("status", 0, "所有生成端点都回这个状态码 (注入 4xx/5xx)")
	requireKey := fs.String("require-key", "", "要求上游 key 必须等于它")
	needSession := fs.Bool("require-session", false, "要求带 x-opencode-session 头")
	_ = fs.Parse(args)

	m := mockupstream.New(mockupstream.Config{
		CachedTokens:  *cached,
		OutputTokens:  *output,
		TTFTDelay:     *ttft,
		ChunkDelay:    *chunk,
		Status:        *status,
		RequireKey:    *requireKey,
		SessionHeader: *needSession,
	})
	srv := &http.Server{Addr: *addr, Handler: m.Handler(),
		ReadHeaderTimeout: 30 * time.Second}
	fmt.Printf("[mock] 监听 http://%s\n", *addr)
	fmt.Println("[mock] 端点 /v1/chat/completions  /v1/responses  /v1/messages  /v1beta/models/{model}:generateContent  /v1beta/interactions  /v1/models")
	fmt.Println("[mock] 用法: 让代理指向它, 例如")
	fmt.Printf("       UPSTREAM_BASE_URL=http://%s/v1 UPSTREAM_PROVIDER=generic "+
		"UPSTREAM_API_KEY=mock go run ./cmd/simple-llm-router --port 45104\n", *addr)

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	select {
	case err := <-errCh:
		if err != nil && err != http.ErrServerClosed {
			fmt.Fprintf(os.Stderr, "[mock] %v\n", err)
			return 1
		}
	case <-sigCh:
		fmt.Println("\n[mock] bye")
	}
	return 0
}
