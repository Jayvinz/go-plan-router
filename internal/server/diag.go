package server

import (
	"fmt"
	"strings"

	"github.com/Jayvinz/simple-llm-router/internal/cachediag"
	"github.com/Jayvinz/simple-llm-router/internal/logx"
	"github.com/Jayvinz/simple-llm-router/internal/store"
	"github.com/Jayvinz/simple-llm-router/internal/usage"
)

// hitTxt 把命中率百分比渲染成"最多 2 位小数、去掉末位 0"的形式，
// 与面板的 rateTxt 保持一致（100 就写 "100"，不写 "100.00"）。
func hitTxt(v float64) string {
	s := fmt.Sprintf("%.2f", v)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(s, "0")
		s = strings.TrimRight(s, ".")
	}
	return s
}

// logDiag 把缓存诊断写进日志。一行一条，便于 grep 与事后统计。
//
// 每行都带 verdict 标签，直接回答"这轮为什么没命中"：
//
//	[CACHE] ok      rid=.. sid=.. hit=  92% prompt=1394 cached=1280 | cached 增长
//	[CACHE] MISS!   rid=.. sid=.. hit=   0% prompt=2399 cached=0    | 缓存从有到无
//	[CACHE] back    rid=.. sid=.. hit=  58% prompt=66183 cached=38272 | 会话回退
//	                ^ 历史变短, 但前缀是完整的 —— 不是故障, 也不算 MISS
//
// 行里带 rid 是因为结论行是在请求**结束时**才写的，而面板"复制排查信息"里
// 的时间是请求**开始**时刻；按分钟 grep 会漏掉跨过整分边界的长请求，按 rid
// 才能精确命中这一行。
//
// timing 只在 debug 模式下输出（由 _emit 的级别过滤挡掉）。
func (s *Server) logDiag(d *cachediag.Result, u usage.Usage, ttft *float64,
	durMs float64, status int, tim *timing, rid string) *cachediag.Result {
	if tim != nil {
		s.logTiming(rid, u, ttft, durMs, tim)
	}
	if d == nil || s.diag == nil {
		return nil
	}
	d = s.diag.Record(d, u, ttft, durMs)
	if d == nil {
		return nil
	}
	// 分级: 只有"本该命中却没命中"才算故障。首轮和短 prompt 的 miss 是物理
	// 规律，不是 bug —— 曾经它们也被打成 MISS! 加双重告警，导致真故障被自己的
	// 噪音淹没。
	severity := "ok"
	verdict := d.Verdict
	switch {
	case d.Truncated:
		// 回退/截断既不是故障，也不是"首轮"，单独一个 tag 便于统计。
		severity = "back"
	case d.Compressed:
		// 客户端原地压缩: 内容真的变了，谁也救不了 —— 但也不是 bug。
		severity = "compress"
	case d.Idle:
		// 空闲过期: 内容没变，是上游把它们丢了。既不是 bug 也不是客户端的错。
		severity = "idle"
	case strings.Contains(verdict, "破坏") || strings.Contains(verdict, "下降") ||
		strings.Contains(verdict, "前缀被改写"):
		severity = "alert"
	case d.FirstTurn || d.Prompt <= 1024:
		severity = "info"
	case d.Cached == 0:
		severity = "warn" // 持续 miss，值得看但不一定是 bug
	}
	tag := map[string]string{"alert": "MISS!", "back": "back",
		"compress": "compact", "idle": "idle", "info": "init", "warn": "MISS!",
		"ok": "ok"}[severity]

	prevMsgs := "-"
	if d.PrevMsgs != nil {
		prevMsgs = fmt.Sprintf("%d", *d.PrevMsgs)
	}
	// 命中率与面板同一套规则: 最多 2 位小数、去掉末位 0。原来固定 1 位,
	// 99.98% 会被印成 100.0%, 与面板上的 99.98% 对不上 —— 同一个请求两个
	// 地方给出两个数, 排查时会先怀疑统计坏了。
	line := fmt.Sprintf("[CACHE] %-5s rid=%s sid=%s hit=%5s%% prompt=%-6d cached=%-6d msgs=%d(%s) ",
		tag, rid, truncate(d.SID, 16), hitTxt(d.Hit*100), d.Prompt, d.Cached, d.Msgs, prevMsgs)
	if d.DivergeAt != nil {
		line += fmt.Sprintf("分叉@%d %s ", *d.DivergeAt, d.DivergeText)
	} else if d.DivergeReason != "" {
		line += d.DivergeReason + " "
	}
	if d.SIDChanged {
		line += "[sid已变] "
	}
	// 结论行一律输出（prod 也要）: 这是复盘缓存的最低成本信息。
	s.log.Emit(line+"| "+verdict, logx.LevelInfo)

	// 只有确认是缓存被破坏时才额外打醒目告警。
	if severity != "alert" {
		return d
	}
	prevC := "None"
	if d.PrevCached != nil {
		prevC = fmt.Sprintf("%d", *d.PrevCached)
	}
	// "全额计费" 只在 cached 真的是 0 时成立。实测一条原地压缩后的请求被打了
	// "全额计费"，而它实际命中 33,536 token（压缩点之前的系统提示），只付了
	// 85% —— 数字这么具体的假话，比不报还误导人。
	if d.Cached > 0 {
		lost := d.Prompt - d.Cached
		if lost < 0 {
			lost = 0
		}
		s.log.Emit(fmt.Sprintf("[CACHE] !!!! rid=%s sid=%s 前缀部分失效 -> 重算 %d token "+
			"(命中 %d, prompt=%d 上轮=%s)", rid, truncate(d.SID, 16), lost, d.Cached,
			d.Prompt, prevC), logx.LevelWarn)
	} else {
		s.log.Emit(fmt.Sprintf("[CACHE] !!!! rid=%s sid=%s 前缀失效 -> 本轮全额计费 "+
			"(prompt=%d cached=%d 上轮=%s)", rid, truncate(d.SID, 16), d.Prompt,
			d.Cached, prevC), logx.LevelWarn)
	}
	if d.DivergeText != "" && d.DivergeAt != nil {
		s.log.Emit(fmt.Sprintf("[CACHE] !!!! rid=%s 分叉位置: 第 %d 条消息 %s",
			rid, *d.DivergeAt, d.DivergeText), logx.LevelWarn)
		if *d.DivergeAt == 0 {
			s.log.Emit(fmt.Sprintf("[CACHE] !!!! rid=%s 首条即分叉: 整条前缀作废, 这是最坏情况", rid),
				logx.LevelWarn)
		}
	}
	return d
}

// finishDiag 记录缓存诊断并输出日志；只有 verdict 真的判成"空闲过期"时
// 才把 idle_min 写回请求行。重启后正常命中的请求也会算出与上一轮的间隔供
// 判定使用，但没判 Idle 就不该落库 —— 否则面板和 analyze 会把超过 30 分钟
// 却仍命中的续轮误报成"上游缓存已过期"。
func (s *Server) finishDiag(rowid int64, d *cachediag.Result, u usage.Usage,
	ttft *float64, durMs float64, status int, tim *timing, rid string) {
	rec := s.logDiag(d, u, ttft, durMs, status, tim, rid)
	if rec != nil && rec.Idle && rec.IdleMin != nil {
		v := float64(int(*rec.IdleMin*10+0.5)) / 10
		s.store.SetIdleMin(rowid, v)
	}
}

// logTiming 是 debug 专用: 一个请求的耗时分解。
//
// 为什么要分段而不是只报总时长：总时长 8 秒可能是上游慢，也可能是我们序列化了
// 3MB 的图片，还可能是连接池没命中每次都在做 TLS 握手。三者修法完全不同，
// 只报总数等于没报。
//
// 各段含义（依次累加，prep 之后是上游）：
//
//	prep   读请求体 + JSON 解析 + 会话识别 + 缓存诊断比对 + 序列化
//	acq    从连接池取连接（复用则接近 0，新建含 TLS 握手）
//	hdr    prep 结束 -> 上游响应头到达，含排队与上游 prefill
//	ttft   prep 结束 -> 第一个有内容的 token（流式；非流式等于 hdr）
//	gen    ttft -> 流结束（纯解码时间）
//
// decode 前面的 `~` 表示非流式: 那种情况下拿不到真实首字时刻，只能用总耗时
// 近似，数值会偏低（含上游排队）。
func (s *Server) logTiming(rid string, u usage.Usage, ttft *float64,
	durMs float64, t *timing) {
	if !s.opts.Debug() {
		return
	}
	gen := durMs
	approx := "~"
	// genMs 由转发层给：nil 表示没测（例如非流式按总耗时近似），而 0 表示
	// "只到一个内容帧" —— 上游把整段攒完一次下发，没有可测的吐字窗口。
	// 这两种都不能回退成 total：那样算出来的就是端到端速度，冒充解码速度。
	if t.genMs != nil {
		gen = *t.genMs
		approx = ""
	}
	tps := 0.0
	if gen >= 6 && u.OutputTokens > 0 {
		tps = float64(u.OutputTokens) / (gen / 1000.0)
	}
	ttftMs := -1.0
	if ttft != nil {
		ttftMs = *ttft
	}
	dec := fmt.Sprintf("decode=%s%.1ftok/s", approx, tps)
	if gen < 6 || tps > store.MaxDecodeTPS {
		dec = "decode=n/a(未逐步下发)"
	}
	s.log.Emit(fmt.Sprintf("[TIME] %s prep=%.1f acq=%.1f hdr=%.1f ttft=%.1f "+
		"gen=%.1f total=%.1fms | in=%d cached=%d out=%d %s",
		rid, t.prepMs, t.acqMs, t.hdrMs, ttftMs, gen, durMs,
		u.PromptTokens, u.CachedTokens, u.OutputTokens, dec),
		logx.LevelDebug)
}
