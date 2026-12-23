package store

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Jayvinz/simple-llm-router/internal/keypool"
	"github.com/Jayvinz/simple-llm-router/internal/usage"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "metrics.db"))
	if err != nil {
		t.Fatalf("打开指标库失败: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

func f64(v float64) *float64 { return &v }

// insert 写一条"已完成"的请求，返回 rowid。
func insert(t *testing.T, s *Store, a BeginArgs, fa FinishArgs) int64 {
	t.Helper()
	id := s.Begin(a)
	if id == 0 {
		t.Fatal("Begin 没拿到 rowid")
	}
	s.Finish(id, fa)
	return id
}

func TestBeginFinishRoundTrip(t *testing.T) {
	s := newStore(t)
	insert(t, s, BeginArgs{RID: "r1", Model: "m1", Protocol: "chat", SID: "ses_x",
		MatchLen: 2, Modalities: "text", KeyID: "key_1", Agent: "main"},
		FinishArgs{Status: 200, TTFTms: f64(120), DurationMs: 1000, GenMs: f64(880),
			Usage: usage.Usage{PromptTokens: 1000, CachedTokens: 800,
				OutputTokens: 88, ReasoningTokens: 4,
				CostUSD: f64(0), ListCostUSD: f64(0.5), AllowanceUSD: f64(0.25),
				BillingSource: "go"},
			KeyID: "key_1"})

	rows := s.Requests(10, "", "", "", 0, 0)
	if len(rows) != 1 {
		t.Fatalf("应有 1 行, 得到 %d", len(rows))
	}
	r := rows[0]
	if r["model"] != "m1" || r["status"] != int64(200) {
		t.Fatalf("行内容错误: %+v", r)
	}
	if r["in_flight"] != int64(0) {
		t.Fatal("Finish 之后 in_flight 必须归零，否则面板一直显示进行中")
	}
	// 解码速度 = 输出 / 纯生成耗时
	tps := r["speed_tps"].(float64)
	if tps < 99 || tps > 101 {
		t.Fatalf("解码速度 = %v, want 约 100", tps)
	}
	// 端到端 = 输出 / 总耗时
	e2e := r["speed_e2e_tps"].(float64)
	if e2e < 87 || e2e > 89 {
		t.Fatalf("端到端速度 = %v, want 约 88", e2e)
	}
	if r["cache_rate"].(float64) != 0.8 {
		t.Fatalf("命中率 = %v", r["cache_rate"])
	}
	if r["time"] == "" || r["stamp"] == "" {
		t.Fatal("面板要用 time 与 stamp 两列")
	}
}

func TestSpeedNotRecordedWhenGenerationTooShort(t *testing.T) {
	s := newStore(t)
	// 上游把整个响应塞进一个 TCP 包时，首字与结尾同一瞬间被观测到，
	// gen=0.4ms + 141 token 会算出 141000 t/s，污染面板平均值。
	insert(t, s, BeginArgs{RID: "r1", Model: "m", Protocol: "chat"},
		FinishArgs{Status: 200, DurationMs: 0.4, GenMs: f64(0.4),
			Usage: usage.Usage{OutputTokens: 141}})
	rows := s.Requests(10, "", "", "", 0, 0)
	if rows[0]["speed_tps"] != nil {
		t.Fatalf("生成耗时不足 6ms 时不该记速度, 得到 %v", rows[0]["speed_tps"])
	}
}

func TestFirstTurnOnlyOncePerSession(t *testing.T) {
	s := newStore(t)
	for i := 0; i < 3; i++ {
		insert(t, s, BeginArgs{RID: "r", Model: "m", Protocol: "chat",
			SID: "ses_same"}, FinishArgs{Status: 200})
	}
	rows := s.Requests(10, "", "", "", 0, 0)
	firsts := 0
	for _, r := range rows {
		if r["first_turn"] == int64(1) {
			firsts++
		}
	}
	if firsts != 1 {
		t.Fatalf("同一会话只有第一条是首轮, 得到 %d", firsts)
	}
}

func TestSummaryAggregates(t *testing.T) {
	s := newStore(t)
	insert(t, s, BeginArgs{RID: "r1", Model: "m1", Protocol: "chat", Stream: true},
		FinishArgs{Status: 200, DurationMs: 2000, GenMs: f64(1000),
			Usage: usage.Usage{PromptTokens: 1000, CachedTokens: 500,
				OutputTokens: 100, ListCostUSD: f64(0.3)}})
	insert(t, s, BeginArgs{RID: "r2", Model: "m1", Protocol: "responses"},
		FinishArgs{Status: 500, DurationMs: 100, Usage: usage.Usage{}})

	sum := s.Summary(24, "")
	if sum.Total != 2 || sum.OK != 1 || sum.Failed != 1 {
		t.Fatalf("汇总计数错误: %+v", sum)
	}
	if sum.PromptTokens != 1000 || sum.CachedTokens != 500 || sum.OutputTokens != 100 {
		t.Fatalf("token 汇总错误: %+v", sum)
	}
	if sum.CacheRate != 0.5 {
		t.Fatalf("命中率 = %v", sum.CacheRate)
	}
	if sum.Streams != 1 {
		t.Fatalf("流式计数 = %d", sum.Streams)
	}
	// 解码吞吐 = 100 / 1.0s
	if sum.SpeedTPS == nil || *sum.SpeedTPS < 99 || *sum.SpeedTPS > 101 {
		t.Fatalf("解码吞吐 = %v", sum.SpeedTPS)
	}
	// 端到端 = 100 / 2.0s
	if sum.SpeedE2ETPS == nil || *sum.SpeedE2ETPS < 49 || *sum.SpeedE2ETPS > 51 {
		t.Fatalf("端到端吞吐 = %v", sum.SpeedE2ETPS)
	}
	if sum.Periods.Today.Requests != 2 {
		t.Fatalf("今日请求数 = %d", sum.Periods.Today.Requests)
	}
	if sum.RowsAllTime != 2 {
		t.Fatalf("累计行数 = %d", sum.RowsAllTime)
	}
}

func TestBreakdownAndCallersAndKeys(t *testing.T) {
	s := newStore(t)
	insert(t, s, BeginArgs{RID: "r1", Model: "m1", Protocol: "chat",
		Caller: "caller_aaaa", KeyID: "key_1"},
		FinishArgs{Status: 200, Usage: usage.Usage{PromptTokens: 100, CachedTokens: 50,
			OutputTokens: 10, AllowanceUSD: f64(0.1)}})
	insert(t, s, BeginArgs{RID: "r2", Model: "m2", Protocol: "chat",
		Caller: "caller_bbbb", KeyID: "key_2"},
		FinishArgs{Status: 200, Usage: usage.Usage{PromptTokens: 200, CachedTokens: 0,
			OutputTokens: 20, AllowanceUSD: f64(0.2)}})

	bd := s.Breakdown(24)
	if len(bd) != 2 {
		t.Fatalf("逐模型行数 = %d", len(bd))
	}
	calls := s.Callers(24)
	if len(calls) != 2 {
		t.Fatalf("调用方行数 = %d", len(calls))
	}
	ks := s.KeyStats(24)
	if len(ks) != 2 {
		t.Fatalf("key 行数 = %d", len(ks))
	}
}

func TestRequestFiltersAndPagination(t *testing.T) {
	s := newStore(t)
	for i := 0; i < 5; i++ {
		st := 200
		if i%2 == 1 {
			st = 500
		}
		model := "m1"
		if i >= 3 {
			model = "m2"
		}
		insert(t, s, BeginArgs{RID: "r", Model: model, Protocol: "chat",
			KeyID: "key_1"}, FinishArgs{Status: st})
	}
	// 分页：只有 limit 时早期记录会被最近几百条挤出去
	page1 := s.Requests(2, "", "", "", 0, 0)
	page2 := s.Requests(2, "", "", "", 0, 2)
	if len(page1) != 2 || len(page2) != 2 {
		t.Fatalf("分页长度 = %d / %d", len(page1), len(page2))
	}
	if page1[0]["id"] == page2[0]["id"] {
		t.Fatal("第二页不能重复第一页的行")
	}
	if got := s.CountRequests("", "", "", 0); got != 5 {
		t.Fatalf("总数 = %d", got)
	}
	// 模型过滤
	if got := s.CountRequests("m2", "", "", 0); got != 2 {
		t.Fatalf("m2 总数 = %d", got)
	}
	// 状态过滤：err 同时包含 NULL（进行中/崩溃）—— 对排查的人来说都属于没成功
	// i = 0,2,4 成功；i = 1,3 失败
	if got := s.CountRequests("", "ok", "", 0); got != 3 {
		t.Fatalf("成功数 = %d, want 3", got)
	}
	if got := s.CountRequests("", "err", "", 0); got != 2 {
		t.Fatalf("失败数 = %d, want 2", got)
	}
	// hours 过滤：0 表示不限时间
	if got := s.CountRequests("", "", "", 0.0001); got != 5 {
		t.Fatalf("一个小时窗口内应有 5 条, 得到 %d", got)
	}
}

func TestExportCSV(t *testing.T) {
	s := newStore(t)
	insert(t, s, BeginArgs{RID: "r1", Model: "模型x", Protocol: "messages"},
		FinishArgs{Status: 200, Usage: usage.Usage{PromptTokens: 10, CachedTokens: 5,
			OutputTokens: 2}})
	var buf bytes.Buffer
	if err := s.WriteCSV(&buf, 24, ""); err != nil {
		t.Fatalf("WriteCSV: %v", err)
	}
	data := buf.Bytes()
	if !strings.HasPrefix(string(data), "\ufeff") {
		t.Fatal("CSV 必须带 BOM，否则 Excel 打开中文是乱码")
	}
	text := string(data)
	if !strings.Contains(text, "时间,模型,流式") {
		t.Fatalf("表头不对: %s", text[:80])
	}
	if !strings.Contains(text, "模型x") {
		t.Fatal("行内容缺失")
	}
}

func TestKeyStatePersistence(t *testing.T) {
	s := newStore(t)
	s.SaveKeyStates([]keypool.DumpState{
		{Kid: "key_1", Label: "main", State: "exhausted", Until: 123, Fails: 3,
			LastError: "no credit", LastStatus: 402},
	})
	rows := s.LoadKeyStates()
	if len(rows) != 1 || rows[0].State != "exhausted" || rows[0].LastStatus != 402 {
		t.Fatalf("key 状态没存住: %+v", rows)
	}
	// 覆盖写：第二次只留一个 key
	s.SaveKeyStates([]keypool.DumpState{{Kid: "key_2", State: "active"}})
	rows = s.LoadKeyStates()
	if len(rows) != 1 || rows[0].Kid != "key_2" {
		t.Fatalf("整表覆盖失败: %+v", rows)
	}
}

func TestPrefixSpool(t *testing.T) {
	s := newStore(t)
	s.SaveSessionPrefix("ses_1", 3, "digest-a")
	s.SaveConvPrefix("ses_1", 5, "digest-b")
	sp, err := s.LoadSessionPrefix()
	if err != nil || len(sp) != 1 || sp[0].Digest != "digest-a" || sp[0].N != 3 {
		t.Fatalf("前缀摘要读回失败: %+v %v", sp, err)
	}
	cp, err := s.LoadConvPrefix()
	if err != nil || len(cp) != 1 || cp[0].Digest != "digest-b" {
		t.Fatalf("conv 摘要读回失败: %+v %v", cp, err)
	}
}

func TestPrevOfSIDIgnoresCancelledRows(t *testing.T) {
	s := newStore(t)
	insert(t, s, BeginArgs{RID: "r1", Model: "m", Protocol: "chat", SID: "ses_1"},
		FinishArgs{Status: 200, Usage: usage.Usage{PromptTokens: 500, CachedTokens: 400},
			TTFTms: f64(10), DurationMs: 100})
	// 取消的一轮：prompt=0。它没有任何缓存信息，不能当"上一轮"，否则空闲时长
	// 会从取消那一刻算起，prev_c 也会被归零。
	insert(t, s, BeginArgs{RID: "r2", Model: "m", Protocol: "chat", SID: "ses_1"},
		FinishArgs{Status: 499, DurationMs: 5, Error: "client disconnected"})

	prev := s.PrevOfSID("ses_1")
	if prev == nil {
		t.Fatal("应能查到上一轮")
	}
	if prev.Prompt != 500 || prev.Cached != 400 {
		t.Fatalf("应跳过 prompt=0 的取消行: %+v", prev)
	}
	if s.PrevOfSID("ses_nope") != nil {
		t.Fatal("不存在的会话应返回 nil")
	}
}

func TestMarkStale(t *testing.T) {
	s := newStore(t)
	// 模拟进程被杀：只 Begin 不 Finish
	s.Begin(BeginArgs{RID: "r1", Model: "m", Protocol: "chat"})
	s.MarkStale()
	rows := s.Requests(10, "", "", "", 0, 0)
	if rows[0]["in_flight"] != int64(0) {
		t.Fatal("启动时应把僵尸行收尾")
	}
	if rows[0]["error"] != "interrupted" {
		t.Fatalf("应标注 interrupted: %v", rows[0]["error"])
	}
}

func TestSetKeyDoesNotFinishRow(t *testing.T) {
	s := newStore(t)
	id := s.Begin(BeginArgs{RID: "r1", Model: "m", Protocol: "chat", KeyID: "key_a"})
	s.SetKey(id, "key_b")
	rows := s.Requests(10, "", "", "", 0, 0)
	if rows[0]["key_id"] != "key_b" {
		t.Fatalf("key 归属没改: %v", rows[0]["key_id"])
	}
	if rows[0]["in_flight"] != int64(1) {
		t.Fatal("换 key 不该把请求标成已结束（面板会以为它跑完了）")
	}
}

func TestUpsertModels(t *testing.T) {
	s := newStore(t)
	items := []map[string]any{
		{"id": "m1", "name": "Model One", "family": "fam",
			"limit":        map[string]any{"context": 1000.0, "output": 100.0},
			"capabilities": map[string]any{"tools": map[string]any{"supported": true}},
			"modalities":   map[string]any{"input": []any{"text", "image"}},
			"go":           map[string]any{"monthly_usage": map[string]any{"go": 42.0}}},
	}
	if n := s.UpsertModels(items); n != 1 {
		t.Fatalf("写入模型数 = %d", n)
	}
	// 面板的 /api/models 走独立只读连接 —— 必须已经提交，否则下拉是空的
	models := s.Models()
	if len(models) != 1 || models[0].ID != "m1" {
		t.Fatalf("模型目录读回失败: %+v", models)
	}
	if !models[0].SupportsImage || !models[0].SupportsTools {
		t.Fatalf("能力标记错误: %+v", models[0])
	}
	// 二次写入是更新而不是重复
	items[0]["name"] = "Renamed"
	s.UpsertModels(items)
	if got := s.Models(); len(got) != 1 || got[0].Name != "Renamed" {
		t.Fatalf("应就地更新: %+v", got)
	}
}

func TestOpenReportsBadPath(t *testing.T) {
	dir := t.TempDir()
	// 目录当库文件：SQLite 会报错，Open 必须把错误往上抛，而不是留一个半死的 Store
	if _, err := Open(dir); err == nil {
		t.Fatal("把目录当库文件应该报错")
	}
}

func TestPeriodsBuckets(t *testing.T) {
	s := newStore(t)
	insert(t, s, BeginArgs{RID: "r", Model: "m", Protocol: "chat"},
		FinishArgs{Status: 200, Usage: usage.Usage{PromptTokens: 10, OutputTokens: 1}})
	p := s.Periods("")
	if p.Today.Requests != 1 {
		t.Fatalf("今日 = %d", p.Today.Requests)
	}
	if p.Today.Label != time.Now().Format("01-02") {
		t.Fatalf("今日标签 = %q", p.Today.Label)
	}
	if p.Month.Label != time.Now().Format("2006-01") {
		t.Fatalf("本月标签 = %q", p.Month.Label)
	}
	if p.Yesterday.Requests != 0 || p.LastMonth.Requests != 0 {
		t.Fatal("历史区间应为空")
	}
	if p.MonthElapsedDays != time.Now().Day() {
		t.Fatalf("月内第几天 = %d", p.MonthElapsedDays)
	}
}

func TestSpeedNotRecordedWhenImplausiblyFast(t *testing.T) {
	s := newStore(t)
	// 54 token / 23ms = 2354 t/s：上游把整段攒到最后一次性下发，算出来的是
	// 下发速度而不是解码速度（同模型长回复实测只有 180~200 t/s）。
	// 这种值不能落库，否则模型的加权解码速度会被抬高好几倍。
	insert(t, s, BeginArgs{RID: "r2", Model: "m", Protocol: "chat"},
		FinishArgs{Status: 200, DurationMs: 7100, GenMs: f64(23),
			Usage: usage.Usage{OutputTokens: 54}})
	rows := s.Requests(10, "", "", "", 0, 0)
	if rows[0]["speed_tps"] != nil {
		t.Fatalf("超过 MaxDecodeTPS 的假解码速度不该记, 得到 %v", rows[0]["speed_tps"])
	}
	// 端到端速度与突发无关，仍应照常给出。
	e2e, ok := rows[0]["speed_e2e_tps"].(float64)
	if !ok || e2e < 7 || e2e > 8 {
		t.Fatalf("端到端速度 = %v, want 约 7.6", rows[0]["speed_e2e_tps"])
	}
}

// TestSummaryFailedExcludesInFlight：正在跑的流式请求 (status IS NULL) 在
// total 里、不在 ok 里，以前 failed=total-ok 会把它算成失败，持续误报。
func TestSummaryFailedExcludesInFlight(t *testing.T) {
	s := newStore(t)
	insert(t, s, BeginArgs{RID: "r1", Model: "m", Protocol: "chat"},
		FinishArgs{Status: 200})
	s.Begin(BeginArgs{RID: "r2", Model: "m", Protocol: "chat", Stream: true})
	sum := s.Summary(24, "")
	if sum.Total != 2 || sum.OK != 1 || sum.Active != 1 || sum.Failed != 0 {
		t.Fatalf("汇总口径错误（失败不应包含进行中）: %+v", sum)
	}
}

// TestPruneBeforeAndRowsCounter：保留期清理能删掉旧行，rows_all_time 读
// sqlite_sequence 仍是累计写入数，不再靠每秒全表 COUNT。
func TestPruneBeforeAndRowsCounter(t *testing.T) {
	s := newStore(t)
	insert(t, s, BeginArgs{RID: "r1", Model: "m", Protocol: "chat"},
		FinishArgs{Status: 200})
	oldTS := float64(time.Now().Add(-100*24*time.Hour).UnixNano()) / 1e9
	if _, err := s.w.Exec("INSERT INTO requests (rid,ts,model,in_flight,status) "+
		"VALUES (?,?,?,0,200)", "r_old", oldTS, "m"); err != nil {
		t.Fatal(err)
	}
	cutoff := float64(time.Now().Add(-90*24*time.Hour).UnixNano()) / 1e9
	if n := s.PruneBefore(cutoff); n != 1 {
		t.Fatalf("应删除 1 行超过保留期的记录, 得到 %d", n)
	}
	if got := len(s.Requests(10, "", "", "", 0, 0)); got != 1 {
		t.Fatalf("清理后应剩 1 行, 得到 %d", got)
	}
	sum := s.Summary(24, "")
	if sum.RowsAllTime != 2 {
		t.Fatalf("rows_all_time 应为累计写入数 2, 得到 %d", sum.RowsAllTime)
	}
}

// TestSetIdleMin：只有确认空闲过期后由 finishDiag 写回 idle_min。
func TestSetIdleMin(t *testing.T) {
	s := newStore(t)
	id := s.Begin(BeginArgs{RID: "r1", Model: "m", Protocol: "chat"})
	s.Finish(id, FinishArgs{Status: 200})
	s.SetIdleMin(id, 42.5)
	rows := s.Requests(10, "", "", "", 0, 0)
	if rows[0]["idle_min"] != 42.5 {
		t.Fatalf("idle_min 写回失败: %v", rows[0]["idle_min"])
	}
}

// TestWriteCSVStreamsSameContent：WriteCSV 直接写 io.Writer 供 HTTP 响应流式
// 输出，内容必须与 ExportCSV 的旧格式一致。
func TestWriteCSVStreamsSameContent(t *testing.T) {
	s := newStore(t)
	insert(t, s, BeginArgs{RID: "r1", Model: "模型x", Protocol: "messages"},
		FinishArgs{Status: 200, Usage: usage.Usage{PromptTokens: 10, CachedTokens: 5,
			OutputTokens: 2}})
	var buf strings.Builder
	if err := s.WriteCSV(&buf, 24, ""); err != nil {
		t.Fatalf("WriteCSV: %v", err)
	}
	text := buf.String()
	if !strings.HasPrefix(text, "\ufeff") || !strings.Contains(text, "模型x") {
		t.Fatalf("流式 CSV 内容不对: %q", text[:min(len(text), 120)])
	}
}
