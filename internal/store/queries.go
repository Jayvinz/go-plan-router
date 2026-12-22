package store

import (
	"bytes"
	"database/sql"
	"encoding/csv"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
)

// PeriodStat 是一个时间区间的累计。
//
// 口径：
//
//	total_tokens = prompt + output（与上游 total_tokens 一致）
//	cached_tokens 是 prompt 的子集，不重复计入 total
//	预估费用优先用 allowance（Go 实际额度消耗），缺失时退化到 list_cost
type PeriodStat struct {
	Requests        int     `json:"requests"`
	OK              int     `json:"ok"`
	TotalTokens     int     `json:"total_tokens"`
	PromptTokens    int     `json:"prompt_tokens"`
	CachedTokens    int     `json:"cached_tokens"`
	OutputTokens    int     `json:"output_tokens"`
	ReasoningTokens int     `json:"reasoning_tokens"`
	CacheRate       float64 `json:"cache_rate"`
	CostUSD         float64 `json:"cost_usd"`
	ListCostUSD     float64 `json:"list_cost_usd"`
	AllowanceUSD    float64 `json:"allowance_usd"`
	EstCostUSD      float64 `json:"est_cost_usd"`
	EstBasis        string  `json:"est_basis"`
	CostCoverage    float64 `json:"cost_coverage"`
}

// PeriodBlock 是带标签的区间（面板上显示"12-15"或"2026-12"）。
type PeriodBlock struct {
	Label string `json:"label"`
	PeriodStat
}

// Periods 是今日 / 昨日 / 本月 / 上月四组累计。
type Periods struct {
	Today            PeriodBlock `json:"today"`
	Yesterday        PeriodBlock `json:"yesterday"`
	Month            PeriodBlock `json:"month"`
	LastMonth        PeriodBlock `json:"last_month"`
	MonthElapsedDays int         `json:"month_elapsed_days"`
}

// dayBounds 返回本地自然日 [00:00, 次日 00:00)。offset=-1 即昨天。
func dayBounds(offset int) (float64, float64) {
	now := time.Now()
	start := time.Date(now.Year(), now.Month(), now.Day()+offset, 0, 0, 0, 0, time.Local)
	return float64(start.Unix()), float64(start.AddDate(0, 0, 1).Unix())
}

// monthBounds 返回本地自然月 [1日00:00, 次月1日00:00)。
func monthBounds(offset int) (float64, float64) {
	now := time.Now()
	start := time.Date(now.Year(), now.Month()+time.Month(offset), 1, 0, 0, 0, 0, time.Local)
	return float64(start.Unix()), float64(start.AddDate(0, 1, 0).Unix())
}

// PeriodStats 是任意时间区间的聚合。start/end 是绝对时间戳。
func (s *Store) PeriodStats(start, end float64, model string) PeriodStat {
	sqlText := `SELECT COUNT(*) total,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN 1 ELSE 0 END) ok,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN prompt_tokens ELSE 0 END) prompt,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN cached_tokens ELSE 0 END) cached,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN output_tokens ELSE 0 END) output,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN reasoning_tokens ELSE 0 END) reasoning,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN allowance_usd ELSE 0 END) allowance,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN list_cost_usd ELSE 0 END) list_cost,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN cost_usd ELSE 0 END) cost,
		COUNT(CASE WHEN status BETWEEN 200 AND 299 AND allowance_usd IS NOT NULL THEN 1 END) allow_rows,
		COUNT(CASE WHEN status BETWEEN 200 AND 299 AND list_cost_usd IS NOT NULL THEN 1 END) list_rows
		FROM requests WHERE ts >= ? AND ts < ?`
	params := []any{start, end}
	if model != "" {
		sqlText += " AND model = ?"
		params = append(params, model)
	}
	var total, ok, prompt, cached, output, reasoning, allowRows, listRows int
	var allowance, listCost, cost float64
	_ = s.r.QueryRow(sqlText, params...).Scan(&total, &ok, &prompt, &cached,
		&output, &reasoning, &allowance, &listCost, &cost, &allowRows, &listRows)

	// Go 订阅下 cost 恒为 0，用它做预估会永远显示 0，所以分优先级。
	estimate, basis := 0.0, "none"
	if allowRows > 0 {
		estimate, basis = allowance, "allowance"
	} else if listRows > 0 {
		estimate, basis = listCost, "list_cost"
	}
	stat := PeriodStat{
		Requests: total, OK: ok, TotalTokens: prompt + output,
		PromptTokens: prompt, CachedTokens: cached, OutputTokens: output,
		ReasoningTokens: reasoning, CostUSD: cost, ListCostUSD: listCost,
		AllowanceUSD: allowance, EstCostUSD: estimate, EstBasis: basis,
	}
	if prompt > 0 {
		stat.CacheRate = float64(cached) / float64(prompt)
	}
	denom := ok
	if denom == 0 {
		denom = 1
	}
	if allowRows > listRows {
		stat.CostCoverage = float64(allowRows) / float64(denom)
	} else {
		stat.CostCoverage = float64(listRows) / float64(denom)
	}
	return stat
}

// Periods 汇总四组区间，供面板顶部展示。
func (s *Store) Periods(model string) Periods {
	d0, d1 := dayBounds(0)
	y0, y1 := dayBounds(-1)
	m0, m1 := monthBounds(0)
	lm0, lm1 := monthBounds(-1)
	now := time.Now()
	return Periods{
		Today: PeriodBlock{
			Label:      time.Unix(int64(d0), 0).Format("01-02"),
			PeriodStat: s.PeriodStats(d0, d1, model),
		},
		Yesterday: PeriodBlock{
			Label:      time.Unix(int64(y0), 0).Format("01-02"),
			PeriodStat: s.PeriodStats(y0, y1, model),
		},
		Month: PeriodBlock{
			Label:      time.Unix(int64(m0), 0).Format("2006-01"),
			PeriodStat: s.PeriodStats(m0, m1, model),
		},
		LastMonth: PeriodBlock{
			Label:      time.Unix(int64(lm0), 0).Format("2006-01"),
			PeriodStat: s.PeriodStats(lm0, lm1, model),
		},
		MonthElapsedDays: now.Day(),
	}
}

// Summary 是面板顶部与 /api/summary 的整体汇总。
type Summary struct {
	WindowHours     float64        `json:"window_hours"`
	Total           int            `json:"total"`
	OK              int            `json:"ok"`
	Failed          int            `json:"failed"`
	Active          int            `json:"active"`
	PromptTokens    int            `json:"prompt_tokens"`
	CachedTokens    int            `json:"cached_tokens"`
	OutputTokens    int            `json:"output_tokens"`
	ReasoningTokens int            `json:"reasoning_tokens"`
	ImageCount      int            `json:"image_count"`
	CacheRate       float64        `json:"cache_rate"`
	AvgTTFTms       *float64       `json:"avg_ttft_ms"`
	AvgDurationMs   *float64       `json:"avg_duration_ms"`
	SpeedE2ETPS     *float64       `json:"speed_e2e_tps"`
	SpeedTPS        *float64       `json:"speed_tps"`
	SpeedTPSAvg     *float64       `json:"speed_tps_avg"`
	CostUSD         float64        `json:"cost_usd"`
	ListCostUSD     float64        `json:"list_cost_usd"`
	AllowanceUSD    float64        `json:"allowance_usd"`
	CostRows        int            `json:"cost_rows"`
	Streams         int            `json:"streams"`
	RowsAllTime     int            `json:"rows_all_time"`
	DBBytes         int64          `json:"db_bytes"`
	DBPath          string         `json:"db_path"`
	Periods         Periods        `json:"periods"`
	Sessions        int            `json:"sessions"`
	NewSessions     int            `json:"new_sessions"`
	Reused          int            `json:"reused"`
	Recovered       int            `json:"recovered"`
	Pool            map[string]any `json:"pool"`
	Instance        map[string]any `json:"instance"`
}

// Summary 计算窗口内的汇总。
func (s *Store) Summary(hours float64, model string) Summary {
	since := float64(time.Now().UnixNano())/1e9 - hours*3600
	where := "WHERE ts >= ?"
	params := []any{since}
	if model != "" {
		where += " AND model = ?"
		params = append(params, model)
	}
	row := s.r.QueryRow(`SELECT COUNT(*) total,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN 1 ELSE 0 END) ok,
		SUM(CASE WHEN in_flight=1 THEN 1 ELSE 0 END) active,
		-- 失败只统计已结束且非 2xx 的行：in_flight 的请求 status 为 NULL，
		-- 以前 total-ok 会把正在跑的流式请求也算成失败，长流式期间一直误报。
		SUM(CASE WHEN in_flight=0 AND (status IS NULL OR status NOT BETWEEN 200 AND 299)
		         THEN 1 ELSE 0 END) failed,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN prompt_tokens ELSE 0 END) prompt,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN cached_tokens ELSE 0 END) cached,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN output_tokens ELSE 0 END) output,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN reasoning_tokens ELSE 0 END) reasoning,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN image_count ELSE 0 END) images,
		AVG(CASE WHEN status BETWEEN 200 AND 299 AND ttft_ms IS NOT NULL THEN ttft_ms END) ttft,
		AVG(CASE WHEN status BETWEEN 200 AND 299 AND duration_ms IS NOT NULL THEN duration_ms END) dur,
		-- 端到端吞吐: 输出 token / 总耗时, 含着首字的等待, 与"我等了多久"同量纲。
		-- 分子分母必须取同一组行; 旧写法分子是全量 output, 分母只统计
		-- gen_ms>0 的行, 有 token 却没计入时间的请求就把平均值抬高。
		SUM(CASE WHEN status BETWEEN 200 AND 299 AND output_tokens > 0
		          AND duration_ms >= 6 THEN output_tokens ELSE 0 END)
		  / NULLIF(SUM(CASE WHEN status BETWEEN 200 AND 299 AND output_tokens > 0
		                     AND duration_ms >= 6 THEN duration_ms ELSE 0 END) / 1000.0, 0) tps_e2e,
		-- 解码吞吐: 输出 token / (总耗时 - 首字), 反映模型吐字能力。
		-- 500 (store.MaxDecodeTPS) 是可信上限: 超过它的行是上游一次性下发攒出来的
		-- "下发时长速度", 不是模型吐字速度, 存的时候就没写 speed_tps; 老库里的
		-- 这种值也在这里一起滤掉, 否则平均值会被几百上千 t/s 的样本拉高。
		SUM(CASE WHEN status BETWEEN 200 AND 299 AND gen_ms >= 6
		          AND speed_tps IS NOT NULL AND speed_tps <= 500
		         THEN output_tokens ELSE 0 END)
		  / NULLIF(SUM(CASE WHEN status BETWEEN 200 AND 299 AND gen_ms >= 6
		                     AND speed_tps IS NOT NULL AND speed_tps <= 500
		                    THEN gen_ms ELSE 0 END) / 1000.0, 0) tps_dec,
		AVG(CASE WHEN status BETWEEN 200 AND 299 AND speed_tps IS NOT NULL
		         AND speed_tps <= 500 THEN speed_tps END) tps_avg,
		SUM(CASE WHEN status BETWEEN 200 AND 299 AND stream=1 THEN 1 ELSE 0 END) streams,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN cost_usd ELSE 0 END) cost,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN list_cost_usd ELSE 0 END) list_cost,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN allowance_usd ELSE 0 END) allowance,
		COUNT(CASE WHEN status BETWEEN 200 AND 299 AND list_cost_usd IS NOT NULL THEN 1 END) cost_rows
		FROM requests `+where, params...)

	var total, ok, active, failed, prompt, cached, output, reasoning, images, streams, costRows int
	var ttft, dur, tpsE2E, tpsDec, tpsAvg, cost, listCost, allowance sql.NullFloat64
	_ = row.Scan(&total, &ok, &active, &failed, &prompt, &cached, &output, &reasoning,
		&images, &ttft, &dur, &tpsE2E, &tpsDec, &tpsAvg, &streams, &cost,
		&listCost, &allowance, &costRows)

	// rows_all_time 读 sqlite_sequence（AUTOINCREMENT 的累计分配值，O(1)），
	// 不再每秒对 requests 做一次全表 COUNT(*)。含义是"累计写入过的请求数"，
	// 保留期清理掉旧行后这个累计值仍然单调不减。极老的库若没有
	// sqlite_sequence 表，退回取主键最大值（同样走 PK 索引，O(1)）。
	var allTime int
	if err := s.r.QueryRow("SELECT COALESCE((SELECT seq FROM sqlite_sequence " +
		"WHERE name='requests'), 0)").Scan(&allTime); err != nil {
		_ = s.r.QueryRow("SELECT COALESCE(MAX(id), 0) FROM requests").Scan(&allTime)
	}

	out := Summary{
		WindowHours: hours, Total: total, OK: ok, Failed: failed, Active: active,
		PromptTokens: prompt, CachedTokens: cached, OutputTokens: output,
		ReasoningTokens: reasoning, ImageCount: images,
		AvgTTFTms: nullToPtr(ttft), AvgDurationMs: nullToPtr(dur),
		SpeedE2ETPS: nullToPtr(tpsE2E), SpeedTPS: nullToPtr(tpsE2E),
		SpeedTPSAvg: nullToPtr(tpsAvg),
		CostUSD:     cost.Float64, ListCostUSD: listCost.Float64,
		AllowanceUSD: allowance.Float64, CostRows: costRows, Streams: streams,
		RowsAllTime: allTime, DBBytes: s.Size(), DBPath: s.path,
	}
	// speed_tps 的口径：优先用"输出/纯生成耗时"的加权值，缺失时退化到平均。
	if tpsDec.Valid {
		out.SpeedTPS = nullToPtr(tpsDec)
	} else {
		out.SpeedTPS = nullToPtr(tpsAvg)
	}
	if prompt > 0 {
		out.CacheRate = float64(cached) / float64(prompt)
	}
	out.Periods = s.Periods(model)
	if out.Pool == nil {
		out.Pool = map[string]any{}
	}
	if out.Instance == nil {
		out.Instance = map[string]any{}
	}
	return out
}

func nullToPtr(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	f := v.Float64
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil
	}
	return &f
}

// BreakdownRow 是逐模型聚合的一行。
type BreakdownRow struct {
	Model         string   `json:"model"`
	Total         int      `json:"total"`
	OK            int      `json:"ok"`
	PromptTokens  int      `json:"prompt_tokens"`
	CachedTokens  int      `json:"cached_tokens"`
	OutputTokens  int      `json:"output_tokens"`
	ImageCount    int      `json:"image_count"`
	CacheRate     float64  `json:"cache_rate"`
	AvgTTFTms     *float64 `json:"avg_ttft_ms"`
	AvgDurationMs *float64 `json:"avg_duration_ms"`
	SpeedE2ETPS   *float64 `json:"speed_e2e_tps"`
	SpeedTPS      *float64 `json:"speed_tps"`
	CostUSD       float64  `json:"cost_usd"`
	ListCostUSD   float64  `json:"list_cost_usd"`
	AllowanceUSD  float64  `json:"allowance_usd"`
}

// Breakdown 按模型聚合。
//
// token / 命中率 / 速度只统计 2xx: 请求数与成功率是全量口径(要能看出失败),
// 但把失败行的 token 也算进模型分母, 会让命中率与速度无缘无故变低 —— 与
// Summary 的口径必须一致, 否则同一段时间两处数字对不上。
func (s *Store) Breakdown(hours float64) []BreakdownRow {
	since := float64(time.Now().UnixNano())/1e9 - hours*3600
	rows, err := s.r.Query(`SELECT model,
		COUNT(*) total,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN 1 ELSE 0 END) ok,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN prompt_tokens ELSE 0 END) prompt,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN cached_tokens ELSE 0 END) cached,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN output_tokens ELSE 0 END) output,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN image_count ELSE 0 END) images,
		AVG(CASE WHEN status BETWEEN 200 AND 299 THEN ttft_ms END) ttft,
		AVG(CASE WHEN status BETWEEN 200 AND 299 THEN duration_ms END) dur,
		SUM(CASE WHEN status BETWEEN 200 AND 299 AND output_tokens > 0
		          AND duration_ms >= 6 THEN output_tokens ELSE 0 END) / NULLIF(
		  SUM(CASE WHEN status BETWEEN 200 AND 299 AND output_tokens > 0
		           AND duration_ms >= 6 THEN duration_ms ELSE 0 END) / 1000.0, 0) tps_e2e,
		SUM(CASE WHEN status BETWEEN 200 AND 299 AND gen_ms >= 6
		          AND speed_tps IS NOT NULL AND speed_tps <= 500
		         THEN output_tokens ELSE 0 END) / NULLIF(
		  SUM(CASE WHEN status BETWEEN 200 AND 299 AND gen_ms >= 6
		           AND speed_tps IS NOT NULL AND speed_tps <= 500
		          THEN gen_ms ELSE 0 END) / 1000.0, 0) tps_dec,
		AVG(CASE WHEN status BETWEEN 200 AND 299 AND speed_tps <= 500
		         THEN speed_tps END) tps_avg,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN cost_usd ELSE 0 END) cost,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN list_cost_usd ELSE 0 END) list_cost,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN allowance_usd ELSE 0 END) allowance
		FROM requests WHERE ts >= ? GROUP BY model ORDER BY total DESC`, since)
	if err != nil {
		return []BreakdownRow{}
	}
	defer func() { _ = rows.Close() }()
	out := []BreakdownRow{}
	for rows.Next() {
		var r BreakdownRow
		var prompt, cached, output, images sql.NullInt64
		var ttft, dur, e2e, dec, avg, cost, listCost, allowance sql.NullFloat64
		if err := rows.Scan(&r.Model, &r.Total, &r.OK, &prompt, &cached, &output,
			&images, &ttft, &dur, &e2e, &dec, &avg, &cost, &listCost,
			&allowance); err != nil {
			continue
		}
		if r.Model == "" {
			r.Model = "(空)"
		}
		r.PromptTokens, r.CachedTokens = int(prompt.Int64), int(cached.Int64)
		r.OutputTokens, r.ImageCount = int(output.Int64), int(images.Int64)
		if r.PromptTokens > 0 {
			r.CacheRate = float64(r.CachedTokens) / float64(r.PromptTokens)
		}
		r.AvgTTFTms, r.AvgDurationMs = nullToPtr(ttft), nullToPtr(dur)
		r.SpeedE2ETPS = nullToPtr(e2e)
		if dec.Valid {
			r.SpeedTPS = nullToPtr(dec)
		} else {
			r.SpeedTPS = nullToPtr(avg)
		}
		r.CostUSD, r.ListCostUSD = cost.Float64, listCost.Float64
		r.AllowanceUSD = allowance.Float64
		out = append(out, r)
	}
	return out
}

// CallerRow 是按调用方分账的一行。
type CallerRow struct {
	Caller       string   `json:"caller"`
	Total        int      `json:"total"`
	OK           int      `json:"ok"`
	PromptTokens int      `json:"prompt_tokens"`
	CachedTokens int      `json:"cached_tokens"`
	OutputTokens int      `json:"output_tokens"`
	CacheRate    float64  `json:"cache_rate"`
	AllowanceUSD float64  `json:"allowance_usd"`
	LastTS       *float64 `json:"last_ts"`
	Models       int      `json:"models"`
	Sessions     int      `json:"sessions"`
}

// Callers 按调用方聚合。
//
// 多人共用一个代理时，'谁在用、用了多少' 是最先要回答的问题。caller 是访问
// 口令的哈希短码，不存明文；未启用鉴权时全部是 default。
func (s *Store) Callers(hours float64) []CallerRow {
	since := float64(time.Now().UnixNano())/1e9 - hours*3600
	rows, err := s.r.Query(`SELECT COALESCE(NULLIF(caller,''),'default') caller,
		COUNT(*) total,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN 1 ELSE 0 END) ok,
		SUM(prompt_tokens) prompt, SUM(cached_tokens) cached,
		SUM(output_tokens) output, SUM(allowance_usd) allowance,
		MAX(ts) last_ts, COUNT(DISTINCT model) models,
		COUNT(DISTINCT sid) sessions
		FROM requests WHERE ts >= ? GROUP BY caller ORDER BY total DESC`, since)
	if err != nil {
		return []CallerRow{}
	}
	defer func() { _ = rows.Close() }()
	out := []CallerRow{}
	for rows.Next() {
		var r CallerRow
		var prompt, cached, output, models, sessions sql.NullInt64
		var allowance, lastTS sql.NullFloat64
		if err := rows.Scan(&r.Caller, &r.Total, &r.OK, &prompt, &cached, &output,
			&allowance, &lastTS, &models, &sessions); err != nil {
			continue
		}
		r.PromptTokens, r.CachedTokens = int(prompt.Int64), int(cached.Int64)
		r.OutputTokens = int(output.Int64)
		if r.PromptTokens > 0 {
			r.CacheRate = float64(r.CachedTokens) / float64(r.PromptTokens)
		}
		r.AllowanceUSD = allowance.Float64
		r.LastTS = nullToPtr(lastTS)
		r.Models, r.Sessions = int(models.Int64), int(sessions.Int64)
		out = append(out, r)
	}
	return out
}

// KeyStat 是按 key 聚合的一行。
type KeyStat struct {
	KeyID        string   `json:"key_id"`
	Total        int      `json:"total"`
	OK           int      `json:"ok"`
	PromptTokens int      `json:"prompt_tokens"`
	CachedTokens int      `json:"cached_tokens"`
	OutputTokens int      `json:"output_tokens"`
	CacheRate    float64  `json:"cache_rate"`
	AllowanceUSD float64  `json:"allowance_usd"`
	LastTS       *float64 `json:"last_ts"`
}

// KeyStats 按 key 聚合。
//
// 这里只算"这个 key 服务了多少"，不代表上游的剩余额度 —— 剩余额度上游不提供
// 接口，只能靠错误码间接判断。
func (s *Store) KeyStats(hours float64) []KeyStat {
	since := float64(time.Now().UnixNano())/1e9 - hours*3600
	rows, err := s.r.Query(`SELECT COALESCE(key_id,'') key_id, COUNT(*) total,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN 1 ELSE 0 END) ok,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN prompt_tokens ELSE 0 END) prompt,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN cached_tokens ELSE 0 END) cached,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN output_tokens ELSE 0 END) output,
		SUM(CASE WHEN status BETWEEN 200 AND 299 THEN allowance_usd ELSE 0 END) allowance,
		MAX(ts) last_ts
		FROM requests WHERE ts >= ? GROUP BY key_id`, since)
	if err != nil {
		return []KeyStat{}
	}
	defer func() { _ = rows.Close() }()
	out := []KeyStat{}
	for rows.Next() {
		var r KeyStat
		var prompt, cached, output sql.NullInt64
		var allowance, lastTS sql.NullFloat64
		if err := rows.Scan(&r.KeyID, &r.Total, &r.OK, &prompt, &cached, &output,
			&allowance, &lastTS); err != nil {
			continue
		}
		r.PromptTokens, r.CachedTokens = int(prompt.Int64), int(cached.Int64)
		r.OutputTokens = int(output.Int64)
		if r.PromptTokens > 0 {
			r.CacheRate = float64(r.CachedTokens) / float64(r.PromptTokens)
		}
		r.AllowanceUSD = allowance.Float64
		r.LastTS = nullToPtr(lastTS)
		out = append(out, r)
	}
	return out
}

// requestFilter 把面板的筛选条件翻译成 SQL。明细、总数和 CSV 共用，免得口径漂移。
//
// hours > 0 才加时间条件：0 表示"不限时间"。
func requestFilter(model, status, keyID string, hours float64) (string, []any) {
	var where []string
	var params []any
	if model != "" {
		where = append(where, "model = ?")
		params = append(params, model)
	}
	switch status {
	case "err":
		// NULL 归到 err 是有意的：in_flight 的请求或中途崩溃留下的记录，对
		// 排查的人来说都属于"没成功"。
		where = append(where, "(status IS NULL OR status NOT BETWEEN 200 AND 299)")
	case "ok":
		where = append(where, "status BETWEEN 200 AND 299")
	}
	if keyID != "" {
		where = append(where, "key_id = ?")
		params = append(params, keyID)
	}
	if hours > 0 {
		where = append(where, "ts >= ?")
		params = append(params, float64(time.Now().UnixNano())/1e9-hours*3600)
	}
	return strings.Join(where, " AND "), params
}

var requestCols = []string{
	"id", "rid", "ts", "model", "stream", "protocol", "status", "sid",
	"match_len", "ttft_ms", "duration_ms", "gen_ms", "speed_tps", "cost_usd",
	"list_cost_usd", "allowance_usd", "billing_source", "prompt_tokens",
	"cached_tokens", "output_tokens", "reasoning_tokens", "image_count",
	"audio_count", "video_count", "modalities", "error", "in_flight",
	"key_id", "agent", "first_turn", "truncated", "compressed", "idle_min",
	"caller",
}

func scanRequestRow(rows *sql.Rows) (map[string]any, bool) {
	holders := make([]any, len(requestCols))
	ptrs := make([]any, len(requestCols))
	for i := range holders {
		ptrs[i] = &holders[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return nil, false
	}
	out := make(map[string]any, len(requestCols)+4)
	for i, name := range requestCols {
		out[name] = normalizeSQLValue(holders[i])
	}
	return out, true
}

func normalizeSQLValue(v any) any {
	switch x := v.(type) {
	case []byte:
		return string(x)
	case nil:
		return nil
	}
	return v
}

// Requests 是最近的逐请求明细，面板表格用。
//
// status 过滤只认 ok / err 两种粗粒度。分页靠 offset + limit —— 只有 limit 时
// 早期记录会被最近几百条挤出去（实际踩过：eco 模型的 19 条记录全在最近 200
// 条之外，看起来像"没记录"）。
func (s *Store) Requests(limit int, model, status, keyID string, hours float64, offset int) []map[string]any {
	clause, params := requestFilter(model, status, keyID, hours)
	sqlText := "SELECT " + strings.Join(requestCols, ",") + " FROM requests"
	if clause != "" {
		sqlText += " WHERE " + clause
	}
	sqlText += " ORDER BY id DESC LIMIT ? OFFSET ?"
	if limit < 1 {
		limit = 1
	}
	if limit > 2000 {
		limit = 2000
	}
	if offset < 0 {
		offset = 0
	}
	params = append(params, limit, offset)
	rows, err := s.r.Query(sqlText, params...)
	if err != nil {
		return []map[string]any{}
	}
	defer func() { _ = rows.Close() }()
	out := []map[string]any{}
	for rows.Next() {
		d, ok := scanRequestRow(rows)
		if !ok {
			continue
		}
		if ts, ok := d["ts"].(float64); ok {
			t := time.Unix(0, int64(ts*1e9))
			d["time"] = t.Format("15:04:05")
			// 面板的"复制排查信息"按钮用这个时间对照日志；日志行的时间列是
			// 01-02 15:04:05（不带年份），所以这里按同一格式下发，免得前端用
			// 浏览器时区去拼 —— 面板可能从别的时区的机器上打开。
			// 注意这是请求开始时刻，日志里的 [CACHE] 结论行在结束时才写；
			// 按 rid grep 更稳（结论行带 rid=）。
			d["stamp"] = t.Format("01-02 15:04:05")
		}
		prompt := asInt(d["prompt_tokens"])
		cached := asInt(d["cached_tokens"])
		rate := 0.0
		if prompt != 0 {
			rate = float64(cached) / float64(prompt)
		}
		d["cache_rate"] = rate
		dur := asFloat(d["duration_ms"])
		output := asInt(d["output_tokens"])
		if dur >= 6 && output > 0 {
			d["speed_e2e_tps"] = float64(output) / (dur / 1000.0)
		} else {
			d["speed_e2e_tps"] = nil
		}
		out = append(out, d)
	}
	return out
}

func asInt(v any) int {
	switch x := v.(type) {
	case int64:
		return int(x)
	case int:
		return x
	case float64:
		return int(x)
	}
	return 0
}

func asFloat(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	case int:
		return float64(x)
	}
	return 0
}

// CountRequests 是同一套筛选条件下的总条数，给面板分页用。
//
// 必须和 Requests 共用 requestFilter：两边条件一旦不一致，页码就会和实际行数
// 对不上，表现成"翻到第 3 页是空的"这种怪事。
func (s *Store) CountRequests(model, status, keyID string, hours float64) int {
	clause, params := requestFilter(model, status, keyID, hours)
	sqlText := "SELECT COUNT(*) FROM requests"
	if clause != "" {
		sqlText += " WHERE " + clause
	}
	var n int
	_ = s.r.QueryRow(sqlText, params...).Scan(&n)
	return n
}

// WriteCSV 把明细流式写成 CSV（带 BOM，Excel 才能正确识别中文）。
//
// 直接写 io.Writer 而不是先把全部行物化成 map 再拼进 bytes.Buffer：
// 导出"全部"(hours=8760) 时几十万行全读进内存能有几百 MB。
func (s *Store) WriteCSV(out io.Writer, hours float64, keyID string) error {
	clause, params := requestFilter("", "", keyID, 0)
	since := float64(time.Now().UnixNano())/1e9 - hours*3600
	sqlText := "SELECT " + strings.Join(requestCols, ",") + " FROM requests WHERE ts >= ?"
	params = append([]any{since}, params...)
	if clause != "" {
		sqlText += " AND " + clause
	}
	sqlText += " ORDER BY id DESC"
	rows, err := s.r.Query(sqlText, params...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	if _, err := out.Write([]byte("\ufeff")); err != nil {
		return err
	}
	w := csv.NewWriter(out)
	if err := w.Write([]string{"时间", "模型", "流式", "协议", "Agent", "首轮",
		"回退", "压缩", "空闲min", "状态", "Key", "首字ms", "持续ms", "生成ms",
		"解码t/s", "端到端t/s", "输入", "缓存命中", "命中率", "输出", "推理",
		"实扣USD", "牌价USD", "额度USD", "计费来源", "图片", "模态", "会话",
		"匹配", "错误"}); err != nil {
		return err
	}
	for rows.Next() {
		d, ok := scanRequestRow(rows)
		if !ok {
			continue
		}
		prompt, cached := asInt(d["prompt_tokens"]), asInt(d["cached_tokens"])
		outTokens := asInt(d["output_tokens"])
		dur := asFloat(d["duration_ms"])
		rateText := ""
		if prompt != 0 {
			rateText = fmt.Sprintf("%.1f%%", float64(cached)/float64(prompt)*100)
		}
		var e2e any
		if dur >= 6 && outTokens > 0 {
			e2e = round(float64(outTokens)/(dur/1000.0), 2)
		}
		ts := asFloat(d["ts"])
		if err := w.Write([]string{
			time.Unix(0, int64(ts*1e9)).Format("2006-01-02 15:04:05"),
			str(d["model"]), yesNo(asInt(d["stream"]) == 1), str(d["protocol"]),
			str(d["agent"]), flag(d["first_turn"]), flag(d["truncated"]),
			flag(d["compressed"]), cell(numOrEmpty(d["idle_min"])),
			cell(nullable(d["status"])), str(d["key_id"]),
			cell(numOrEmpty(d["ttft_ms"])), cell(numOrEmpty(d["duration_ms"])),
			cell(numOrEmpty(d["gen_ms"])), cell(numOrEmpty(d["speed_tps"])),
			cell(e2e),
			strconv.Itoa(prompt), strconv.Itoa(cached), rateText,
			strconv.Itoa(outTokens), strconv.Itoa(asInt(d["reasoning_tokens"])),
			cell(nullable(d["cost_usd"])), cell(nullable(d["list_cost_usd"])),
			cell(nullable(d["allowance_usd"])), str(d["billing_source"]),
			strconv.Itoa(asInt(d["image_count"])), str(d["modalities"]),
			str(d["sid"]), strconv.Itoa(asInt(d["match_len"])), str(d["error"]),
		}); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	w.Flush()
	return w.Error()
}

// ExportCSV 是 WriteCSV 的内存版（测试与小数据量调用方用）。
func (s *Store) ExportCSV(hours float64, keyID string) []byte {
	var buf bytes.Buffer
	_ = s.WriteCSV(&buf, hours, keyID)
	return buf.Bytes()
}

func round(v float64, digits int) float64 {
	p := math.Pow(10, float64(digits))
	return math.Round(v*p) / p
}

func str(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	if v == nil {
		return ""
	}
	return fmt.Sprintf("%v", v)
}

func yesNo(b bool) string {
	if b {
		return "是"
	}
	return "否"
}

func flag(v any) string {
	if asInt(v) == 1 {
		return "是"
	}
	return ""
}

func numOrEmpty(v any) any {
	switch x := v.(type) {
	case float64:
		return round(x, 2)
	case int64:
		return x
	case nil:
		return ""
	}
	return v
}

func nullable(v any) any {
	if v == nil {
		return ""
	}
	return v
}

// cell 把任意值渲染成 CSV 里的一格。nil 与空串都渲染成空 —— Excel 打开时
// 空单元格比 "NULL" 更接近原始语义。
func cell(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int64:
		return strconv.FormatInt(x, 10)
	case int:
		return strconv.Itoa(x)
	}
	return fmt.Sprintf("%v", v)
}
