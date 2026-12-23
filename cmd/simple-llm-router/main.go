package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Jayvinz/simple-llm-router/internal/cachediag"
	"github.com/Jayvinz/simple-llm-router/internal/config"
	"github.com/Jayvinz/simple-llm-router/internal/instance"
	"github.com/Jayvinz/simple-llm-router/internal/keypool"
	"github.com/Jayvinz/simple-llm-router/internal/logx"
	"github.com/Jayvinz/simple-llm-router/internal/portutil"
	"github.com/Jayvinz/simple-llm-router/internal/server"
	"github.com/Jayvinz/simple-llm-router/internal/session"
	"github.com/Jayvinz/simple-llm-router/internal/store"
	"github.com/Jayvinz/simple-llm-router/internal/upstream"
)

func main() {
	setupConsole()
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) > 0 {
		switch args[0] {
		case "version", "--version", "-version":
			fmt.Printf("simple-llm-router %s\n", config.Version)
			return 0
		case "autostart":
			return autostartMain(args[1:])
		case "mock":
			return mockMain(args[1:])
		case "analyze-cache", "analyze":
			return analyzeMain(args[1:])
		case "help", "-h", "--help":
			usage()
			return 0
		}
	}

	// .env 必须从实例目录读，而实例目录本身可能由 --dir 指定 —— 所以先扫一遍
	// 参数。顺序不能反：.env 里的值是其余 flag 的默认值。
	dir := config.PrescanDir(args)
	config.LoadDotEnv(dir)

	opts, err := config.Parse(args)
	if err != nil {
		if errors.Is(err, config.ErrVersionRequested) {
			fmt.Printf("simple-llm-router %s\n", config.Version)
			return 0
		}
		fmt.Fprintf(os.Stderr, "[proxy] 参数错误: %v\n", err)
		fmt.Fprintf(os.Stderr, "[proxy] 用 --help 看完整用法\n")
		return 2
	}
	for _, w := range opts.Warnings {
		fmt.Fprintf(os.Stderr, "[proxy] %s\n", w)
	}

	// 日志要在端口探测之前就绪: 自启场景下没有控制台给人看，端口冲突这种事
	// 只能靠落盘的日志事后确认。
	var rot *logx.RotatingLog
	if opts.LogFile != "" {
		rot, err = logx.OpenLog(opts.LogFile, opts.LogMaxBytes, opts.LogBackups)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[proxy] 日志文件打开失败, 仅输出到控制台: %v\n", err)
			rot = nil
		}
	}
	log := logx.New(rot, opts.Debug())
	defer log.Close()

	if rot != nil {
		log.Raw("")
		rot.Write(fmt.Sprintf("===== %s 启动 name=%s dir=%s port=%d db=%s mode=%s =====",
			time.Now().Format("2006-01-02 15:04:05"), opts.Name, opts.Dir,
			opts.Port, opts.DBPath, opts.LogMode))
	}

	// 同目录只允许一个实例：两个进程共用一个 metrics.db 会让账混在一起，
	// 面板上分不清是谁的数据。换端口是允许的，换目录才是"另一个实例"。
	if !opts.Force {
		if cur, ok := instance.Load(opts.Dir); ok && cur.Alive() && cur.PID != os.Getpid() {
			log.Raw(fmt.Sprintf("[proxy] 启动失败: 目录 %s 下已有实例在运行", opts.Dir))
			log.Raw(fmt.Sprintf("[proxy]   name=%s pid=%d port=%d 启动于 %s",
				cur.Name, cur.PID, cur.Port, cur.Started))
			log.Raw("[proxy]   同一个目录共享一份 metrics.db, 不允许两个进程同时写")
			log.Raw("[proxy]   处理: 先结束那个实例; 或在另一个目录启动 (--dir <目录>)")
			log.Raw("[proxy]   确认要用同一个库: 加 --force")
			log.ToFile(fmt.Sprintf("启动失败: 目录 %s 下已有实例在运行 (name=%s pid=%d port=%d)",
				opts.Dir, cur.Name, cur.PID, cur.Port))
			return 1
		}
	}

	st, err := store.Open(opts.DBPath)
	if err != nil {
		log.Raw(fmt.Sprintf("[proxy] 启动失败: 指标库 %s 打不开: %v", opts.DBPath, err))
		log.ToFile(fmt.Sprintf("启动失败: 指标库 %s 打不开: %v", opts.DBPath, err))
		return 1
	}
	defer st.Close()
	st.MarkStale()
	// 请求明细按保留期清理（默认 90 天，PROXY_RETENTION_DAYS=0 关闭）。
	// 常驻进程不清理的话 requests 表会无限增长，面板聚合与导出越来越慢。
	stopRetention := make(chan struct{})
	defer close(stopRetention)
	if opts.RetentionDays > 0 {
		go runRetention(st, log, time.Duration(opts.RetentionDays)*24*time.Hour, stopRetention)
	}

	keys, warn := keypool.Build(opts.KeysRaw, opts.SingleKey, opts.KeyMode)
	if warn != "" {
		log.Raw("[proxy] " + warn)
	}
	if restored := keys.LoadState(st.LoadKeyStates()); restored > 0 {
		log.Raw(fmt.Sprintf("[proxy] 已恢复 %d 个 key 的状态", restored))
	}
	// key 状态落库放到后台 goroutine：SetOnChange 回调是在 key 池互斥锁内
	// 调用的，同步写库会让突发限流时所有请求的 Pick 都卡在锁上等一次
	// DELETE+INSERT 事务。回调只做非阻塞投递，容量 1 的通道天然合并同一时刻
	// 的多次变化（只保留最新快照）。
	keyStateCh := make(chan []keypool.DumpState, 1)
	keys.SetOnChange(func(rows []keypool.DumpState) {
		select {
		case keyStateCh <- rows:
		default:
			select {
			case <-keyStateCh:
			default:
			}
			select {
			case keyStateCh <- rows:
			default:
			}
		}
	})
	stopKeyPersist := make(chan struct{})
	keyPersistDone := make(chan struct{})
	go func() {
		defer close(keyPersistDone)
		for {
			select {
			case rows := <-keyStateCh:
				st.SaveKeyStates(rows)
			case <-stopKeyPersist:
				// 退出前把还没落盘的最新快照写掉。
				select {
				case rows := <-keyStateCh:
					st.SaveKeyStates(rows)
				default:
				}
				return
			}
		}
	}()
	defer func() {
		close(stopKeyPersist)
		<-keyPersistDone
	}()

	// 上游 key 全部来自服务端: 客户端不自带，所以不配就真的没有 key 可用。
	switch n := keys.Len(); {
	case n == 0:
		log.Raw("[proxy] !! 未配置上游 key: 所有 /v1 请求都会返回 503")
		log.Raw("[proxy] !! 在 .env 里设置 UPSTREAM_API_KEYS (或 OPENCODE_API_KEYS)")
		log.Raw("[proxy] !! 客户端不能自带上游 key, 这一步必须由服务端配置")
	case n == 1:
		log.Raw("[proxy] 已配置 1 个上游 key")
	default:
		mode := "串行 (用完一个换下一个)"
		if keys.Mode() == keypool.ModeBalance {
			mode = "负载均衡 (同一会话固定同一个 key)"
			// 仅当权重真的存在差异时才写“按权重分摊”：40:40 这种等权配置
			// （哪怕数字不是 1）说“按权重分摊”会让人误以为配置没生效。
			if keys.Weighted() {
				mode += " · 按权重分摊"
			}
		}
		log.Raw(fmt.Sprintf("[proxy] 已配置 %d 个上游 key · %s", n, mode))
	}
	if keys.Len() > 1 {
		bal := keys.Mode() == keypool.ModeBalance
		for _, k := range keys.Snapshot() {
			extra := ""
			if bal {
				// 期望占比直接印出来: 配错权重时（比如两份都漏写）第一眼就能
				// 看出"说好的 28.6%"根本没生效。
				extra = fmt.Sprintf(" · 权重 %s (期望 %.1f%%)",
					strconv.FormatFloat(k.Weight, 'f', -1, 64), k.Share*100)
			}
			log.Raw(fmt.Sprintf("[proxy]   %-10s %-18s %-10s%s",
				k.Label, k.Masked, k.StateLabel, extra))
		}
	}

	loopback := opts.Loopback()
	if len(opts.AccessKeys) > 0 {
		log.Raw(fmt.Sprintf("[proxy] 下游访问鉴权: 已开启 (%d 个口令)", len(opts.AccessKeys)))
		log.Raw("[proxy]   客户端 Authorization = 访问口令; 上游 key 由服务端池提供, 客户端看不到")
		if len(opts.AdminKeys) > 0 {
			log.Raw(fmt.Sprintf("[proxy] 面板管理口令: 已开启 (%d 个, 与下游口令分开)", len(opts.AdminKeys)))
		} else {
			log.Raw("[proxy] !! 面板沿用下游访问口令: 拿到 API 口令的人也能看面板/改 key 状态")
			log.Raw("[proxy] !! 公网部署请另设 PROXY_ADMIN_KEYS (或 --admin-key) 与下游口令分开")
		}
	} else if len(opts.AdminKeys) > 0 {
		log.Raw(fmt.Sprintf("[proxy] 面板管理口令: 已开启 (%d 个); 下游访问鉴权未开启", len(opts.AdminKeys)))
		if !loopback && keys.Len() > 0 {
			log.Raw("[proxy] !! 警告: 监听地址是 " + opts.Host + ", 且未启用下游访问鉴权")
			log.Raw("[proxy] !! 任何能访问此端口的人都会用你的 key 花你的额度")
			log.Raw("[proxy] !! 建议加 --access-key <口令> 或设置 PROXY_ACCESS_KEYS")
		}
	} else if !loopback && keys.Len() > 0 {
		log.Raw("[proxy] !! 警告: 监听地址是 " + opts.Host + ", 且未启用下游访问鉴权")
		log.Raw("[proxy] !! 任何能访问此端口的人都会用你的 key 花你的额度")
		log.Raw("[proxy] !! 建议加 --access-key <口令> 或设置 PROXY_ACCESS_KEYS")
		log.Raw("[proxy] !! 只想本机用 -> 改回 --host 127.0.0.1")
	} else {
		log.Raw("[proxy] 下游访问鉴权: 未开启 (仅本机可访问)")
	}

	client := upstream.New(upstream.Config{
		Proxy:               opts.Proxy,
		ConnectTimeout:      opts.TimeoutConnect,
		TTFTimeout:          opts.TimeoutTTFT,
		IdleTimeout:         opts.TimeoutIdle,
		PoolIdle:            opts.PoolIdle,
		MaxIdlePerHost:      opts.PoolMaxIdle,
		KeepAlive:           opts.TCPKeepAlive,
		BreakerThreshold:    opts.BreakerThreshold,
		BreakerOpen:         opts.BreakerOpen,
		RetryConn:           opts.ConnRetries,
		HTTP2:               opts.HTTP2,
		HTTP2Ping:           opts.HTTP2Ping,
		HTTP2PingTimeout:    opts.HTTP2PingTimeout,
		HTTP2WriteTimeout:   opts.HTTP2WriteTimeout,
		HTTP2LargeBodyBytes: opts.HTTP2LargeBytes,
		HTTP3:               opts.HTTP3,
	})
	defer client.Close()

	catalog := server.NewCatalog(st, keys, client, opts.Endpoints.Models,
		opts.TimeoutTTFT, opts.ClientHeaders)

	var spool session.Spool
	switch session.Mode(opts.SessionMode) {
	case session.ModeConv, session.ModePrefix:
		// 前缀摘要落盘只对"键由内容决定"的模式有用: conv 的键是 header 的
		// 纯函数，重启本来就不变；off 每次新键，记了也没有下一轮。
		spool = st
	}
	reg := session.NewRegistry(session.Mode(opts.SessionMode), opts.MaxSessions,
		opts.Strip, spool)

	diag := cachediag.New()
	// 没有内存基线时回查库内上一轮 —— 否则重启后的第一条请求永远报"首轮"，
	// 而它往往是"空闲太久，上游缓存已经过期"。只读查询，不参与决策。
	diag.AttachPrevLookup(st.PrevOfSID)
	session.OnFirstStrip(func() {
		log.Warn("[proxy] 注意: 请求含时间类易变文本, 已归一化。")
		log.Warn("[proxy]       若在前缀区, 上游缓存仍会 miss (前缀变了, 非本脚本可控)。")
	})

	// ---- 开始监听 ----
	host, port, ln, err := listen(opts, log)
	if err != nil {
		return 1
	}
	actualPort := port
	inst := instance.New(opts.Name, host, actualPort, opts.Dir, opts.DBPath, config.Version)
	inst.URL = fmt.Sprintf("http://%s:%d", displayHost(host), actualPort)
	if err := instance.Save(opts.Dir, inst); err != nil {
		log.Warn("[proxy] 实例登记写入失败 (不影响运行): %v", err)
	}
	defer instance.Remove(opts.Dir, os.Getpid())

	srv := server.New(server.Deps{
		Opts: opts, Store: st, Keys: keys, Reg: reg, Diag: diag,
		Client: client, Log: log, Catalog: catalog, Inst: inst,
	})
	httpSrv := newHTTPServer(srv, ln)

	// ---- 横幅 ----
	printBanner(log, opts, keys, actualPort, host)

	// 模型目录同步故意放在横幅之后、且异步执行。
	//
	// 它只是为了面板的模型下拉框同步一次目录，却要打一次上游。放在 listen() 之前
	// 同步做，上游慢或不通时进程会卡在"还没绑定端口"上 —— 端口都没起，恰恰在最
	// 需要它起来看现场的时候不可用。实测这个网关的 /v1/models 偶发 20s，启动就
	// 跟着慢 20s；上游彻底不通时更糟，要等到 TTFT 超时才肯继续。
	if opts.SyncModels {
		go func() {
			if n, _ := catalog.Sync(""); n > 0 {
				log.Raw(fmt.Sprintf("[proxy] 模型目录已同步 %d 个", n))
			}
		}()
	}

	// ---- 事件循环 ----
	errCh := make(chan error, 1)
	go func() { errCh <- httpSrv.serve() }()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	select {
	case err := <-errCh:
		if err != nil {
			log.Raw("[proxy] 服务异常退出: " + err.Error())
			return 1
		}
	case sig := <-sigCh:
		log.Raw(fmt.Sprintf("\n[proxy] 收到 %v, 正在退出…", sig))
		httpSrv.shutdown(5 * time.Second)
	}
	instance.Remove(opts.Dir, os.Getpid())
	log.Raw("[proxy] bye")
	return 0
}

// runRetention 定时清理超过保留期的请求明细。启动时先跑一次，之后每 6 小时
// 检查一遍；保留期 <= 0 时调用方不会启动这个 goroutine。
func runRetention(st *store.Store, log *logx.Logger, keep time.Duration, stop <-chan struct{}) {
	prune := func() {
		cutoff := float64(time.Now().Add(-keep).UnixNano()) / 1e9
		if n := st.PruneBefore(cutoff); n > 0 {
			log.Raw(fmt.Sprintf("[proxy] 已清理 %d 条超过 %d 天的请求明细",
				n, int(keep.Hours()/24)))
		}
	}
	prune()
	ticker := time.NewTicker(6 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			prune()
		case <-stop:
			return
		}
	}
}

// listen 绑定端口。--auto-port 时向上顺延找一个空闲端口。
//
// 端口被占用时的报错必须带占用者信息: 直接 bind 失败给出的是
// "address already in use"，用户不知道该杀谁。
func listen(opts *config.Options, log *logx.Logger) (string, int, net.Listener, error) {
	host := opts.Host
	// --port 0 等于"让系统挑一个空闲端口"，与 --auto-port 的区别是它一定会
	// 成功，而且不限于从某个值往上找。
	if opts.Port == 0 {
		ln, err := portutil.Listen(host, 0)
		if err != nil {
			log.Raw(fmt.Sprintf("[proxy] 启动失败: 无法在 %s 上监听: %v", host, err))
			log.ToFile(fmt.Sprintf("启动失败: 无法在 %s 上监听: %v", host, err))
			return "", 0, nil, err
		}
		port := 0
		if addr, ok := ln.Addr().(*net.TCPAddr); ok {
			port = addr.Port
		}
		return host, port, ln, nil
	}
	span := opts.AutoPortSpan
	if span < 0 {
		span = 0
	}
	var lastReason string
	for i := 0; i <= span; i++ {
		port := opts.Port + i
		if port > 65535 {
			break
		}
		reason := portutil.Free(host, port)
		if reason == "" {
			ln, err := portutil.Listen(host, port)
			if err == nil {
				// 用 listener 的真实端口，而不是我们请求的那个 ——
				// --port 0 表示"让系统分配"，此时请求值毫无意义。
				actual := port
				if addr, ok := ln.Addr().(*net.TCPAddr); ok {
					actual = addr.Port
				}
				if i > 0 {
					log.Raw(fmt.Sprintf("[proxy] 端口 %d 被占用 (%s), 自动改用 %d",
						opts.Port, lastReason, actual))
				}
				return host, actual, ln, nil
			}
			reason = err.Error()
		}
		lastReason = reason
		if !opts.AutoPort {
			break
		}
		if i == 0 {
			log.Raw(fmt.Sprintf("[proxy] 端口 %d 不可用 (%s), 正在向上找空闲端口…",
				port, reason))
		}
	}
	if !opts.AutoPort {
		report := portutil.OwnerReport(host, opts.Port)
		lines := []string{fmt.Sprintf("[proxy] 启动失败: 端口 %s:%d 无法绑定 (%s)",
			host, opts.Port, lastReason)}
		lines = append(lines, report...)
		for _, ln := range lines {
			log.Raw(ln)
		}
		// 落盘只记第一行: 完整报告是给人当场看的，写进日志会把一次启动失败
		// 变成十几行噪音。用 ToFile 而不是 Error —— 上面已经用 Raw 印过了，
		// 再走一次控制台就会打两遍。
		log.ToFile(lines[0])
	} else {
		log.Raw(fmt.Sprintf("[proxy] 启动失败: 从 %d 起连续 %d 个端口都不可用 (%s)",
			opts.Port, span+1, lastReason))
		log.ToFile(fmt.Sprintf("启动失败: 从 %d 起连续 %d 个端口都不可用 (%s)",
			opts.Port, span+1, lastReason))
	}
	return "", 0, nil, errors.New("port unavailable")
}

func displayHost(host string) string {
	switch host {
	case "0.0.0.0", "::", "":
		return lanIP()
	}
	return host
}

// lanIP 取本机在局域网里的地址，拿不到就返回 127.0.0.1。
//
// 不是查所有网卡再挑，而是开一个 UDP socket "连" 一个外部地址：UDP 的
// connect 不发包，只是让内核按路由表选好源地址，所以既不会产生流量，也能
// 正确选中真正在用的那块网卡（虚拟网卡、VMware、WSL 之类的不会被误选）。
func lanIP() string {
	conn, err := net.Dial("udp4", "203.0.113.1:80") // TEST-NET-3, 保留给文档用
	if err != nil {
		return "127.0.0.1"
	}
	defer func() { _ = conn.Close() }()
	if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok {
		if addr.IP != nil && !addr.IP.IsLoopback() {
			return addr.IP.String()
		}
	}
	return "127.0.0.1"
}

func printBanner(log *logx.Logger, opts *config.Options, keys *keypool.Pool,
	port int, host string) {
	display := displayHost(host)
	base := fmt.Sprintf("http://%s:%d", display, port)
	lines := []string{
		fmt.Sprintf("[proxy] 监听     %s   (v%s / sqlite)", base, config.Version),
	}
	if !opts.Loopback() {
		lines = append(lines, fmt.Sprintf("[proxy] 绑定     %s:%d (对外可访问)", host, port))
	}
	lines = append(lines,
		fmt.Sprintf("[proxy] 实例     %s · %s", opts.Name, opts.Dir),
		fmt.Sprintf("[proxy] 面板     %s/", base),
		fmt.Sprintf("[proxy] 数据库   %s", opts.DBPath),
		fmt.Sprintf("[proxy] 会话     mode=%s max=%d", opts.SessionMode, opts.MaxSessions),
		fmt.Sprintf("[proxy] 提供商   %s  会话头=%s", opts.Provider,
			yesno(opts.SendSessionHeader, opts.SessionHeaderName, "不发")),
		"[proxy] 身份     "+config.IdentityLabel(opts.ClientIdentity),
	)
	if opts.Base != "" {
		suffix := ""
		if opts.BaseNormalized {
			suffix = " (已自动去掉误填的 chat 路径)"
		}
		lines = append(lines, "[proxy] 上游base "+opts.Base+suffix)
	} else {
		lines = append(lines, "[proxy] 上游base (未设, 用完整地址/老变量)")
	}
	lines = append(lines,
		"[proxy] 上游     "+opts.Endpoints.Chat,
		"[proxy] 上游代理 "+opts.Proxy.Label(),
		fmt.Sprintf("[proxy] 超时     建连 %gs / 首字 %gs / 流内 %gs",
			opts.TimeoutConnect.Seconds(), opts.TimeoutTTFT.Seconds(),
			opts.TimeoutIdle.Seconds()),
		fmt.Sprintf("[proxy] 连接     池空闲 %gs · TCP keepalive %s · 建连重试 %s · 上游协议 %s",
			opts.PoolIdle.Seconds(), yesno(opts.TCPKeepAlive, "开", "关"),
			yesno(opts.ConnRetries > 0, fmt.Sprintf("%d 次", opts.ConnRetries), "关"),
			protocolSummary(opts)),
		fmt.Sprintf("[proxy] 请求上限 单请求体 %dMB · 未授权健康检查只回 ok",
			opts.MaxBodyBytes/(1<<20)),
	)
	if opts.RetentionDays > 0 {
		lines = append(lines, fmt.Sprintf("[proxy] 保留     请求明细 %d 天 (PROXY_RETENTION_DAYS=0 可关闭)",
			opts.RetentionDays))
	} else {
		lines = append(lines, "[proxy] 保留     请求明细不清理 (PROXY_RETENTION_DAYS=0)")
	}
	if opts.BreakerThreshold <= 0 {
		lines = append(lines, "[proxy] 熔断     已关闭")
	} else {
		lines = append(lines, fmt.Sprintf("[proxy] 熔断     %d 次连续失败 -> 快速失败 %gs",
			opts.BreakerThreshold, opts.BreakerOpen.Seconds()))
	}
	available := 0
	for _, k := range keys.Snapshot() {
		if k.Available {
			available++
		}
	}
	if keys.Len() == 0 {
		lines = append(lines, "[proxy] 上游key  n=0 (未配置, /v1 将返回 503)")
	} else {
		lines = append(lines, fmt.Sprintf("[proxy] 上游key  n=%d mode=%s available=%d",
			keys.Len(), keys.Mode(), available))
	}
	lines = append(lines,
		fmt.Sprintf("[proxy] 模型地址 %s/v1/chat/completions", base),
		fmt.Sprintf("[proxy] 响应端点 %s/v1/responses  -> %s", base, opts.Endpoints.Responses),
		fmt.Sprintf("[proxy] 消息端点 %s/v1/messages   -> %s", base, opts.Endpoints.Messages),
		fmt.Sprintf("[proxy] Google端点 %s/v1beta     -> %s", base, opts.Endpoints.Google),
	)
	logDesc := "(仅控制台)"
	if opts.LogFile != "" {
		logDesc = fmt.Sprintf("%s (%sMB x %d)", opts.LogFile,
			trimFloat(float64(opts.LogMaxBytes)/(1<<20)), opts.LogBackups+1)
	}
	lines = append(lines, fmt.Sprintf("[proxy] 日志     %s -> %s", opts.LogMode, logDesc))
	cacheLine := "[proxy] 缓存诊断 已开启"
	if opts.LogMode == "debug" {
		cacheLine += "  (debug: 含逐阶段耗时)"
	}
	lines = append(lines, cacheLine)
	for _, l := range lines {
		log.Raw(l)
	}
}

func yesno(b bool, yes, no string) string {
	if b {
		return yes
	}
	return no
}

// protocolSummary 是启动横幅里上游协议的简述：h1 连接池 / h2 / h3（+ 已配置的探活与写超时）。
func protocolSummary(opts *config.Options) string {
	if opts.HTTP3 {
		return "HTTP/3 开 (QUIC 多路复用 · 忽略 HTTP/2 设置)"
	}
	if !opts.HTTP2 {
		return "HTTP/2 关 (HTTP/1.1 连接池)"
	}
	s := "HTTP/2 开 (多路复用"
	if opts.HTTP2LargeBytes > 0 {
		s += fmt.Sprintf(" · ≥%gMB 走独立 h1", float64(opts.HTTP2LargeBytes)/(1<<20))
	}
	if opts.HTTP2Ping > 0 {
		s += fmt.Sprintf(" · ping %gs/%gs", opts.HTTP2Ping.Seconds(), opts.HTTP2PingTimeout.Seconds())
	}
	if opts.HTTP2WriteTimeout > 0 {
		s += fmt.Sprintf(" · 写超时 %gs", opts.HTTP2WriteTimeout.Seconds())
	}
	return s + ")"
}

func trimFloat(v float64) string {
	s := fmt.Sprintf("%g", v)
	return s
}

func usage() {
	// Windows 上 Args[0] 带 .exe，帮助文本里一路带着它很吵，也让人以为要连后缀
	// 一起敲。只去掉后缀，路径和别名保持原样。
	name := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
	fmt.Printf(`%s %s — 把三套协议 (chat / responses / messages) 原样转发出去

用法:
  %s [选项]                 启动代理
  %s autostart install      注册开机自启 (按当前目录与端口)
  %s autostart status       查看自启是否已注册
  %s autostart uninstall    移除开机自启
  %s mock                   起一个假上游，不花额度做开发
  %s analyze-cache          从指标库出缓存 miss 归因报告
  %s version                打印版本

常用选项:
  --dir <目录>        实例目录 (.env / metrics.db / .instance.json)，默认当前目录
  --name <名字>       实例名，面板上显示，用来区分同时运行的多个实例
  --port <端口>       监听端口 (默认 %d)
  --auto-port         端口被占用时自动向上找一个空闲端口
  --host <地址>       监听地址 (默认 %s)
  --access-key <口令> 启用下游访问鉴权，可重复
  --admin-key <口令>  面板 /api/* 管理口令，可重复 (公网请与下游口令分开)
  --max-request-mb <MB> 单个请求体上限 (默认 64)
  --http2             上游连接协商 HTTP/2 多路复用 (默认关; 并发共享一条 TLS 连接)
  --http2-ping <秒>   HTTP/2 连接空闲多少秒后发 PING 探活 (0 = 关闭)
  --http2-ping-timeout <秒>  PING 等待 ACK 的超时 (默认 15)
  --http2-write-timeout <秒> HTTP/2 写数据无进展的超时 (0 = 关闭)
  --http2-large-mb <MB> 请求体达到该值的请求走独立 HTTP/1.1 连接 (默认 3.5; 0 = 关闭体积分流)
  --http3             上游改用 HTTP/3 (QUIC; 仅直连可用, 有上游代理时忽略; 生效时忽略 --http2)
  --db <路径>         指标库路径 (默认 <dir>/metrics.db)
  --log-file <路径>   日志落盘路径 (默认只输出到控制台)
  --client-identity <名字>  上游看到的客户端身份 (默认 opencode)
  --client-ua <UA>          覆盖 User-Agent
  --client-header "K: V"    额外的身份头, 可重复
  --api-keys <KEY>          上游 key, 可重复; 支持 LABEL=KEY[|权重] (|0=停用)
  --key-mode <模式>         serial (默认) | balance (按会话粘性 + 权重分摊)

客户端身份预设: opencode (默认) / claude-code / codex / cursor / cline /
roo-code / kilo-code / pi / omp / trae / qoder / codebuddy / workbuddy /
antigravity; 另有 generic (只报自己的 UA) / custom / auto。

多实例: 每个实例用不同的 --dir (各自一份 .env 与 metrics.db) 和不同的 --port，
互不干扰。同一个目录不允许两个实例同时运行。

完整选项见 README 与 docs/reference.md。
`, name, config.Version, name, name, name, name, name, name, name,
		config.DefaultPort, config.DefaultHost)
}
