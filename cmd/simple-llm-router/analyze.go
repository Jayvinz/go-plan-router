package main

import (
	"encoding/csv"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Jayvinz/simple-llm-router/internal/config"
	"github.com/Jayvinz/simple-llm-router/internal/store"
)

// analyzeMain 是"缓存 miss 归因"命令行。
//
// 数据源是指标库而不是日志：日志只留最近几份，而库里有全部历史；而且这里的
// 判定要靠"同会话上一轮命中多少"，那本来就是库里的一列。
func analyzeMain(args []string) int {
	fs := flag.NewFlagSet("analyze-cache", flag.ExitOnError)
	dir := fs.String("dir", "", "实例目录 (默认当前目录)")
	db := fs.String("db", "", "指标库路径 (默认 <dir>/metrics.db)")
	hours := fs.Float64("hours", 24, "分析最近多少小时")
	csvOut := fs.String("csv", "", "把逐行明细写到这个 CSV")
	_ = fs.Parse(args)

	d := config.PrescanDir([]string{"--dir", *dir})
	path := *db
	if path == "" {
		path = filepath.Join(d, "metrics.db")
	}
	st, err := store.OpenReadOnly(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[analyze] 打不开指标库 %s: %v\n", path, err)
		return 1
	}
	defer st.Close()

	rows := st.AuditRows(*hours)
	if len(rows) == 0 {
		fmt.Printf("[analyze] %s 最近 %g 小时没有成功请求\n", path, *hours)
		return 0
	}

	// 分类口径（按重要性排序）：
	//   破坏    —— 同会话上一轮 cached>0，这一轮变 0。真问题：前缀被改动了，
	//              整段上下文要重新计费。
	//   持续miss —— 大 prompt 全零命中，但从没命中过。可能前缀一直在变。
	//   首轮/短  —— 物理规律，不算问题。
	//   空闲过期 —— 内容没变，是上游 TTL 到期。
	//   压缩/回退 —— 客户端行为，不是故障。
	type bucket struct {
		name   string
		turns  int
		prompt int
		cached int
		wasted int // 白读的 token（本该命中却没命中）
	}
	buckets := map[string]*bucket{}
	var order []string
	total := bucket{name: "合计"}
	prevCached := map[string]int{}
	prevSeen := map[string]bool{}

	for _, r := range rows {
		var name string
		switch {
		case r.FirstTurn:
			name = "首轮 (正常)"
		case r.Truncated:
			name = "会话回退 (正常)"
		case r.Compressed:
			name = "客户端压缩 (正常)"
		case r.IdleMin >= 30:
			name = "空闲过期 (上游TTL)"
		case r.Prompt <= 1024:
			name = "prompt 过短 (正常)"
		case prevSeen[r.SID] && prevCached[r.SID] > 0 && r.Cached == 0:
			name = "缓存破坏 (需排查)"
		case r.Cached == 0:
			name = "持续 miss (需排查)"
		default:
			name = "命中"
		}
		b, ok := buckets[name]
		if !ok {
			b = &bucket{name: name}
			buckets[name] = b
			order = append(order, name)
		}
		b.turns++
		b.prompt += r.Prompt
		b.cached += r.Cached
		if strings.Contains(name, "需排查") {
			b.wasted += r.Prompt
		}
		total.turns++
		total.prompt += r.Prompt
		total.cached += r.Cached
		prevCached[r.SID] = r.Cached
		prevSeen[r.SID] = true
	}

	sort.Slice(order, func(i, j int) bool {
		return buckets[order[i]].prompt > buckets[order[j]].prompt
	})

	fmt.Printf("\n缓存归因 · %s · 最近 %g 小时 · %d 条成功请求\n\n",
		path, *hours, len(rows))
	fmt.Printf("  %-22s %6s %12s %12s %8s\n", "分类", "轮次", "输入token", "命中token", "命中率")
	for _, name := range order {
		b := buckets[name]
		rate := 0.0
		if b.prompt > 0 {
			rate = float64(b.cached) / float64(b.prompt) * 100
		}
		fmt.Printf("  %-22s %6d %12d %12d %7.1f%%\n", name, b.turns, b.prompt, b.cached, rate)
	}
	rate := 0.0
	if total.prompt > 0 {
		rate = float64(total.cached) / float64(total.prompt) * 100
	}
	fmt.Printf("  %-22s %6d %12d %12d %7.1f%%\n", total.name, total.turns,
		total.prompt, total.cached, rate)

	bad := buckets["缓存破坏 (需排查)"]
	streak := buckets["持续 miss (需排查)"]
	if bad != nil || streak != nil {
		fmt.Println("\n  需要排查的部分:")
		if bad != nil {
			fmt.Printf("    缓存破坏 %d 轮，重算了 %d token —— 前缀被改写了\n",
				bad.turns, bad.wasted)
			fmt.Println("      去看 cache.log 里的 [CACHE] MISS! 行，它会指出分叉在第几条消息")
		}
		if streak != nil {
			fmt.Printf("    持续 miss %d 轮，白读 %d token —— 从没命中过\n",
				streak.turns, streak.wasted)
			fmt.Println("      多半是 prompt 开头就有易变文本（时间戳 / 随机 id）")
		}
	} else {
		fmt.Println("\n  没有需要排查的 miss。")
	}
	fmt.Println()

	if *csvOut != "" {
		if err := writeAuditCSV(*csvOut, rows); err != nil {
			fmt.Fprintf(os.Stderr, "[analyze] 写 CSV 失败: %v\n", err)
			return 1
		}
		fmt.Printf("  明细已写入 %s\n\n", *csvOut)
	}
	return 0
}

func writeAuditCSV(path string, rows []store.AuditRow) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	w := csv.NewWriter(f)
	_ = w.Write([]string{"时间", "模型", "Agent", "Key", "会话", "首轮", "回退",
		"压缩", "空闲min", "输入", "命中", "命中率", "输出"})
	for _, r := range rows {
		rate := ""
		if r.Prompt > 0 {
			rate = fmt.Sprintf("%.1f%%", float64(r.Cached)/float64(r.Prompt)*100)
		}
		_ = w.Write([]string{
			time.Unix(0, int64(r.TS*1e9)).Format("2006-01-02 15:04:05"),
			r.Model, r.Agent, r.KeyID, r.SID,
			boolFlag(r.FirstTurn), boolFlag(r.Truncated), boolFlag(r.Compressed),
			fmt.Sprintf("%.1f", r.IdleMin),
			fmt.Sprint(r.Prompt), fmt.Sprint(r.Cached), rate, fmt.Sprint(r.Output),
		})
	}
	w.Flush()
	return w.Error()
}

func boolFlag(b bool) string {
	if b {
		return "是"
	}
	return ""
}
