// Package store 是 SQLite 指标库。
//
// 并发设计：SQLite 本身只允许一个写者，所以写连接独占一个；读走另一组连接
// （WAL 下读不阻塞写、写不阻塞读），面板每秒三次轮询不会再和请求热路径抢
// 同一把锁。实测面板轮询会把写入吞吐从 3033 打到 561 op/s，这是必须解决的。
//
// 关于提交频率：每条语句都是自己的事务（autocommit），没有再攒批。WAL +
// synchronous=NORMAL 下提交不 fsync，实测本机约 2.6k 次"插入+收尾"/秒 ——
// 而真实负载是每天几千行，余量两个数量级。攒批能再快几倍，代价是面板读到
// 的是滞后数据（需要"读之前先 flush"那套约定），不值得。
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Jayvinz/simple-llm-router/internal/cachediag"
	"github.com/Jayvinz/simple-llm-router/internal/keypool"
	"github.com/Jayvinz/simple-llm-router/internal/session"
	"github.com/Jayvinz/simple-llm-router/internal/usage"

	"modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS requests (
  id             INTEGER PRIMARY KEY AUTOINCREMENT,
  rid            TEXT    NOT NULL,
  ts             REAL    NOT NULL,
  model          TEXT    NOT NULL DEFAULT '',
  stream         INTEGER NOT NULL DEFAULT 0,
  protocol       TEXT    DEFAULT 'chat',
  status         INTEGER,
  sid            TEXT    DEFAULT '',
  match_len      INTEGER DEFAULT 0,
  ttft_ms        REAL,
  duration_ms    REAL,
  gen_ms         REAL,
  speed_tps      REAL,
  cost_usd       REAL,
  list_cost_usd  REAL,
  allowance_usd  REAL,
  billing_source TEXT    DEFAULT '',
  prompt_tokens  INTEGER DEFAULT 0,
  cached_tokens  INTEGER DEFAULT 0,
  output_tokens  INTEGER DEFAULT 0,
  reasoning_tokens INTEGER DEFAULT 0,
  image_count    INTEGER DEFAULT 0,
  audio_count    INTEGER DEFAULT 0,
  video_count    INTEGER DEFAULT 0,
  modalities     TEXT    DEFAULT 'text',
  error          TEXT    DEFAULT '',
  in_flight      INTEGER DEFAULT 1,
  key_id         TEXT    DEFAULT '',
  -- 客户端的 X-Agent-Type: main / subagent / team / compacting。
  -- 这决定了一次请求的形态 (子代理只有 2 条消息, team 首轮会灌整份
  -- transcript, compacting 要读全文), 是拆账的唯一线索。
  agent          TEXT    DEFAULT '',
  -- 该会话的第一条请求。它必然 cached=0, 用来把"首轮本来就 miss"
  -- 和"该命中却没命中"区分开 —— 混在一起看会让 miss 率虚高。
  first_turn     INTEGER DEFAULT 0,
  -- 本轮历史比同会话上一轮短 (回退/截断)。这种 cached 变小是正常的,
  -- 前缀并没有被破坏, 不该算 miss。
  truncated      INTEGER DEFAULT 0,
  -- 客户端原地压缩: 历史被一条 compact-summary 摘要替换, 但会话 id 没变,
  -- 于是同一命名空间里的前缀被改写。压缩点之前的部分仍然命中。
  compressed     INTEGER DEFAULT 0,
  -- 判成"空闲过期"时与上一轮之间的空闲分钟数；只有缓存诊断的 verdict
  -- 真的判成 Idle 才写回（重启后正常命中的续轮保持 0），面板/CSV/analyze
  -- 都以这一列为准。空闲太久导致上游 prompt cache 过期属于物理规律, 不该
  -- 和"前缀被破坏"混在一张账上。
  idle_min       REAL    DEFAULT 0,
  -- 调用方身份: 启用访问鉴权后按访问口令的哈希归类。
  caller         TEXT    DEFAULT 'default'
);
CREATE INDEX IF NOT EXISTS idx_req_ts    ON requests(ts DESC);
CREATE INDEX IF NOT EXISTS idx_req_model ON requests(model);
CREATE INDEX IF NOT EXISTS idx_req_stat  ON requests(status);

-- 会话前缀摘要: 重启后靠它把"同一个会话"认回来。
-- 存的不是消息本身, 而是一条前缀链的滚动摘要 —— 只有前缀逐条一致才相等,
-- 所以既能精确识别, 又只占 ~60 字节/条 (整个表几 MB 上限)。
CREATE TABLE IF NOT EXISTS session_prefix (
  digest   TEXT PRIMARY KEY,
  sid      TEXT NOT NULL,
  n        INTEGER NOT NULL,
  seen_ts  REAL NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sp_seen ON session_prefix(seen_ts DESC);

-- conv 模式的会话摘要: 键由 X-Conversation-ID 决定, 重启不会变, 所以这里
-- 存的不是身份而是**上一轮历史的滚动摘要** —— 只为重启后还能算出"前缀匹配
-- 了多少条"。没有它的话, 进程一重启 CacheDiag 的内存基线就空了, 面板上每条
-- 都会写成"前缀匹配 0 条", 而 0 条既可能是空闲太久缓存过期, 也可能是历史
-- 真的被改写, 两者靠同一个 0 分不开。
CREATE TABLE IF NOT EXISTS conv_prefix (
  sid      TEXT PRIMARY KEY,
  n        INTEGER NOT NULL,
  digest   TEXT NOT NULL,
  seen_ts  REAL NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_cp_seen ON conv_prefix(seen_ts DESC);

CREATE TABLE IF NOT EXISTS keys (
  kid         TEXT PRIMARY KEY,
  label       TEXT DEFAULT '',
  state       TEXT DEFAULT 'active',
  until       REAL DEFAULT 0,
  fails       INTEGER DEFAULT 0,
  last_error  TEXT DEFAULT '',
  last_status INTEGER DEFAULT 0,
  updated_at  REAL
);

CREATE TABLE IF NOT EXISTS models (
  id            TEXT PRIMARY KEY,
  name          TEXT,
  context       INTEGER,
  max_output    INTEGER,
  efforts       TEXT,
  input_mods    TEXT,
  supports_tools INTEGER,
  supports_image INTEGER,
  family        TEXT,
  go_limit      INTEGER,
  fetched_at    REAL
);
`

// MIN_GEN_MS_FOR_TPS 是"低于这个生成耗时就不记速度"的门槛。
//
// 实测踩到过：上游把整个响应塞进一个 TCP 包发完，首字与结尾同一瞬间被观测到，
// gen 只有 0.4ms，141 tokens 于是算出 141000 t/s。这个数字会污染面板的算术
// 平均（实测把它从 122 拉到 484，虚高 4 倍），而且它看起来"像个正常数值"，
// 比明显异常更难发现。6ms 以下已小于一个缓存块/一个 token 的合理解码时间，
// 属测量盲区，宁可不报，也不要报一个假数。
const minGenMsForTPS = 6.0

// MaxDecodeTPS 是"可信解码速度"的上限，超过它就不再记录 speed_tps。
//
// 为什么需要这道闸：short 回复常被上游攒到最后一次性下发，首字到末字只有
// 150~400ms 却吐了上百 token，算出 500~900 t/s；短到极致（54 token / 23ms）
// 甚至算出 2354 t/s。而同一网关同一模型的长回复稳定在 180~200 t/s —— 500
// 相当于每 token 2ms，任何真实模型单流都做不到。超过就意味着分母只是"下发
// 时长"而不是"吐字时长"，这个数不是解码速度，宁可不存。
// 面板的 TPS_MAX 与聚合 SQL 里的 500 必须和这里保持一致。
const MaxDecodeTPS = 500.0

// SID_WINDOW_DAYS 是"首轮"判定的取数窗口。只认最近这么多天出现过的会话：
// 标签只对活跃会话有意义，而 requests 表会按保留期清理（默认 90 天，见
// PROXY_RETENTION_DAYS），全量 DISTINCT 会让启动耗时和内存随时间线性上涨。
const sidWindowDays = 30

var registerOnce sync.Once
var driverWrite, driverRead string

func registerDrivers() {
	registerOnce.Do(func() {
		dw := &sqlite.Driver{}
		dw.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, _ string) error {
			for _, p := range []string{
				"journal_mode = WAL",
				"synchronous = NORMAL",
				"busy_timeout = 30000",
				"foreign_keys = off",
			} {
				if _, err := conn.ExecContext(context.Background(), "pragma "+p, nil); err != nil {
					return err
				}
			}
			return nil
		})
		dr := &sqlite.Driver{}
		dr.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, _ string) error {
			for _, p := range []string{
				"journal_mode = WAL",
				"synchronous = NORMAL",
				"busy_timeout = 30000",
				"query_only = 1",
			} {
				if _, err := conn.ExecContext(context.Background(), "pragma "+p, nil); err != nil {
					return err
				}
			}
			return nil
		})
		driverWrite, driverRead = "ogp-writer", "ogp-reader"
		sql.Register(driverWrite, dw)
		sql.Register(driverRead, dr)
	})
}

// Store 是指标库。
type Store struct {
	path string
	w    *sql.DB
	r    *sql.DB

	mu sync.Mutex // 保护 sids 与需要串行的写事务
	// sids 是最近 sidWindowDays 天出现过的会话 id -> 最近出现时间(unix 秒)。
	// 运行期也要淘汰窗口外的条目，否则长期挂着的进程里这张表会随唯一会话数
	// 线性增长（启动时只加载了 30 天窗口，运行期以前只进不出）。
	sids      map[string]float64
	sidWrites int
}

// Open 打开（必要时创建）指标库。
func Open(path string) (*Store, error) {
	registerDrivers()
	if dir := strings.TrimSpace(path); dir != "" {
		if idx := strings.LastIndexAny(dir, "/\\"); idx > 0 {
			if err := os.MkdirAll(dir[:idx], 0o755); err != nil {
				return nil, err
			}
		}
	}
	w, err := sql.Open(driverWrite, path)
	if err != nil {
		return nil, err
	}
	w.SetMaxOpenConns(1)
	w.SetMaxIdleConns(1)
	w.SetConnMaxLifetime(0)
	if _, err := w.Exec(schema); err != nil {
		_ = w.Close()
		return nil, fmt.Errorf("建表失败: %w", err)
	}
	if err := migrate(w); err != nil {
		_ = w.Close()
		return nil, fmt.Errorf("迁移失败: %w", err)
	}
	r, err := sql.Open(driverRead, path)
	if err != nil {
		_ = w.Close()
		return nil, err
	}
	r.SetMaxOpenConns(8)
	r.SetMaxIdleConns(8)
	s := &Store{path: path, w: w, r: r}
	s.sids = s.loadSeenSIDs()
	return s, nil
}

func migrate(db *sql.DB) error {
	have := map[string]bool{}
	rows, err := db.Query("PRAGMA table_info(requests)")
	if err != nil {
		return err
	}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return err
		}
		have[name] = true
	}
	_ = rows.Close()
	adds := [][2]string{
		{"gen_ms", "REAL"}, {"speed_tps", "REAL"}, {"cost_usd", "REAL"},
		{"list_cost_usd", "REAL"}, {"allowance_usd", "REAL"},
		{"billing_source", "TEXT DEFAULT ''"},
		{"caller", "TEXT DEFAULT 'default'"},
		{"key_id", "TEXT DEFAULT ''"},
		{"protocol", "TEXT DEFAULT 'chat'"},
		{"agent", "TEXT DEFAULT ''"},
		{"first_turn", "INTEGER DEFAULT 0"},
		{"truncated", "INTEGER DEFAULT 0"},
		{"compressed", "INTEGER DEFAULT 0"},
		{"idle_min", "REAL DEFAULT 0"},
	}
	for _, a := range adds {
		if have[a[0]] {
			continue
		}
		if _, err := db.Exec("ALTER TABLE requests ADD COLUMN " + a[0] + " " + a[1]); err != nil {
			return err
		}
	}
	for _, stmt := range []string{
		"CREATE INDEX IF NOT EXISTS idx_req_key ON requests(key_id)",
		"CREATE INDEX IF NOT EXISTS idx_req_sid ON requests(sid)",
	} {
		if _, err := db.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// Path 返回库文件路径（横幅与 /health 用）。
func (s *Store) Path() string { return s.path }

// Size 返回库文件字节数。
func (s *Store) Size() int64 {
	if st, err := os.Stat(s.path); err == nil {
		return st.Size()
	}
	return 0
}

// Close 关库。
func (s *Store) Close() {
	if s.r != nil {
		_ = s.r.Close()
	}
	if s.w != nil {
		_ = s.w.Close()
	}
}

// OpenReadOnly 以只读方式打开一个已有的库（分析工具用）。
//
// 不建表、不迁移、不写：分析工具的职责是看历史，改历史不是它的事。
func OpenReadOnly(path string) (*Store, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	registerDrivers()
	r, err := sql.Open(driverRead, path)
	if err != nil {
		return nil, err
	}
	r.SetMaxOpenConns(2)
	r.SetMaxIdleConns(2)
	return &Store{path: path, r: r, sids: map[string]float64{}}, nil
}

// AuditRow 是缓存归因需要的最小一行。
type AuditRow struct {
	SID        string
	TS         float64
	Model      string
	Agent      string
	KeyID      string
	Prompt     int
	Cached     int
	Output     int
	FirstTurn  bool
	Truncated  bool
	Compressed bool
	IdleMin    float64
}

// AuditRows 取出窗口内所有成功且有过输入的请求，按时间正序。
//
// 只要 prompt_tokens > 0 的行：取消（499）那一轮没有任何缓存信息，把它算进
// 归因只会让"上一轮命中多少"变成 0。
func (s *Store) AuditRows(hours float64) []AuditRow {
	since := float64(time.Now().UnixNano())/1e9 - hours*3600
	rows, err := s.r.Query(`SELECT sid, ts, model, agent, key_id, prompt_tokens,
		cached_tokens, output_tokens, first_turn, truncated, compressed, idle_min
		FROM requests
		WHERE ts >= ? AND status BETWEEN 200 AND 299 AND prompt_tokens > 0
		ORDER BY ts`, since)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []AuditRow
	for rows.Next() {
		var r AuditRow
		var sid, model, agent, keyID sql.NullString
		var ts sql.NullFloat64
		var prompt, cached, output, first, trunc, comp sql.NullInt64
		var idle sql.NullFloat64
		if err := rows.Scan(&sid, &ts, &model, &agent, &keyID, &prompt, &cached,
			&output, &first, &trunc, &comp, &idle); err != nil {
			continue
		}
		r.SID, r.Model, r.Agent, r.KeyID = sid.String, model.String,
			agent.String, keyID.String
		r.TS, r.IdleMin = ts.Float64, idle.Float64
		r.Prompt, r.Cached, r.Output = int(prompt.Int64), int(cached.Int64),
			int(output.Int64)
		r.FirstTurn, r.Truncated, r.Compressed = first.Int64 == 1,
			trunc.Int64 == 1, comp.Int64 == 1
		out = append(out, r)
	}
	return out
}

// MarkStale 收尾进程异常退出留下的 in_flight=1 僵尸行。
func (s *Store) MarkStale() {
	_, _ = s.w.Exec("UPDATE requests SET in_flight=0, error=CASE WHEN error='' " +
		"THEN 'interrupted' ELSE error END WHERE in_flight=1")
}

func (s *Store) loadSeenSIDs() map[string]float64 {
	out := map[string]float64{}
	since := float64(time.Now().Unix()) - sidWindowDays*86400
	rows, err := s.r.Query(
		"SELECT sid, MAX(ts) FROM requests WHERE sid<>'' AND ts>=? GROUP BY sid", since)
	if err != nil {
		// 标签是纯展示功能，指标库出问题绝不该让整个代理起不来。
		fmt.Fprintf(os.Stderr, "[proxy] 载入会话 id 失败, 首轮标签将偏保守: %v\n", err)
		return out
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var sid string
		var ts sql.NullFloat64
		if err := rows.Scan(&sid, &ts); err == nil {
			out[sid] = ts.Float64
		}
	}
	return out
}

// BeginArgs 是插入一行请求所需的字段。
type BeginArgs struct {
	RID        string
	Model      string
	Stream     bool
	Protocol   string
	SID        string
	MatchLen   int
	ImageCount int
	AudioCount int
	VideoCount int
	Modalities string
	Caller     string
	KeyID      string
	Agent      string
	FirstTurn  bool
	Truncated  bool
	Compressed bool
	IdleMin    float64
}

// Begin 插入一行"进行中"的请求，返回 rowid。
func (s *Store) Begin(a BeginArgs) int64 {
	if a.Protocol == "" {
		a.Protocol = usage.ProtoChat
	}
	if a.Modalities == "" {
		a.Modalities = "text"
	}
	if a.Caller == "" {
		a.Caller = "default"
	}
	first := 1
	if a.FirstTurn {
		first = 1
	} else {
		first = 0
	}
	s.mu.Lock()
	// "首轮"在这里判定，和写入放在同一个临界区：少一次加锁，也免掉"调用方
	// 必须在 Begin 之前登记 sid"这种一改就容易忘的约定。
	now := float64(time.Now().UnixNano()) / 1e9
	if first == 0 && a.SID != "" {
		if _, seen := s.sids[a.SID]; !seen {
			first = 1
		}
	}
	if a.SID != "" {
		s.sids[a.SID] = now
		s.sidWrites++
		if s.sidWrites%1024 == 0 {
			cutoff := now - sidWindowDays*86400
			for sid, ts := range s.sids {
				if ts < cutoff {
					delete(s.sids, sid)
				}
			}
		}
	}
	res, err := s.w.Exec(`INSERT INTO requests
		(rid,ts,model,stream,protocol,sid,match_len,image_count,audio_count,
		 video_count,modalities,caller,key_id,agent,first_turn,truncated,
		 compressed,idle_min)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		a.RID, now, a.Model, boolToInt(a.Stream),
		a.Protocol, a.SID, a.MatchLen, a.ImageCount, a.AudioCount,
		a.VideoCount, a.Modalities, a.Caller, a.KeyID, a.Agent, first,
		boolToInt(a.Truncated), boolToInt(a.Compressed), a.IdleMin)
	s.mu.Unlock()
	if err != nil {
		fmt.Fprintf(os.Stderr, "[proxy] 指标写入失败: %v\n", err)
		return 0
	}
	id, _ := res.LastInsertId()
	return id
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// FinishArgs 是一次请求结束时能补全的字段。
type FinishArgs struct {
	Status     int
	TTFTms     *float64
	DurationMs float64
	GenMs      *float64
	Usage      usage.Usage
	Error      string
	KeyID      string
}

// Finish 把结果写回那一行。
func (s *Store) Finish(rowid int64, a FinishArgs) {
	if rowid == 0 {
		return
	}
	sets := []string{"in_flight=0", "status=?", "duration_ms=?", "error=?",
		"prompt_tokens=?", "cached_tokens=?", "output_tokens=?",
		"reasoning_tokens=?", "cost_usd=?", "list_cost_usd=?",
		"allowance_usd=?", "billing_source=?"}
	vals := []any{a.Status, a.DurationMs, a.Error, a.Usage.PromptTokens,
		a.Usage.CachedTokens, a.Usage.OutputTokens, a.Usage.ReasoningTokens,
		a.Usage.CostUSD, a.Usage.ListCostUSD, a.Usage.AllowanceUSD,
		a.Usage.BillingSource}
	if a.TTFTms != nil {
		sets = append(sets, "ttft_ms=?")
		vals = append(vals, *a.TTFTms)
	}
	if a.GenMs != nil {
		sets = append(sets, "gen_ms=?")
		vals = append(vals, *a.GenMs)
	}
	if a.KeyID != "" {
		sets = append(sets, "key_id=?")
		vals = append(vals, a.KeyID)
	}
	// 速度统一在存储层兜底计算：
	//   流式   gen_ms = 首字后到结束的纯生成耗时
	//   非流式 gen_ms 未提供 -> 用 duration 近似（TTFT 与总时长大致同位）
	if a.Usage.OutputTokens > 0 {
		gen := a.DurationMs
		if a.GenMs != nil {
			gen = *a.GenMs
		}
		if gen >= minGenMsForTPS {
			tps := float64(a.Usage.OutputTokens) / (gen / 1000.0)
			// 超过物理上限的"解码速度"只说明上游一次性下发，不是模型吐字速度，
			// 存下来只会污染平均值，留空由面板显示 —。
			if tps <= MaxDecodeTPS {
				sets = append(sets, "speed_tps=?")
				vals = append(vals, tps)
			}
		}
	}
	vals = append(vals, rowid)
	if _, err := s.w.Exec("UPDATE requests SET "+strings.Join(sets, ",")+" WHERE id=?", vals...); err != nil {
		fmt.Fprintf(os.Stderr, "[proxy] 指标收尾失败: %v\n", err)
	}
}

// SetKey 只改这一行的归属 key，不动 in_flight / status。
//
// 换 key 重试时用。不能复用 Finish：它会把 in_flight 置 0，于是面板在请求
// 还在跑的时候就已经把它当成"已结束"。
func (s *Store) SetKey(rowid int64, keyID string) {
	if rowid == 0 {
		return
	}
	_, _ = s.w.Exec("UPDATE requests SET key_id=? WHERE id=?", keyID, rowid)
}

// SetIdleMin 把"判成空闲过期"的空闲分钟数写回请求行。
//
// 不在 Begin 时写：那时只是知道与上一轮的间隔，还不知道本轮 verdict 是不是
// 真的 Idle；只有 finishDiag 确认 Idle 才调用这里。
func (s *Store) SetIdleMin(rowid int64, minutes float64) {
	if rowid == 0 {
		return
	}
	_, _ = s.w.Exec("UPDATE requests SET idle_min=? WHERE id=?", minutes, rowid)
}

// PruneBefore 删除 ts < cutoff 的请求明细，返回删除行数。
//
// 供后台保留期清理调用（PROXY_RETENTION_DAYS）。请求表会无限增长：默认每
// 天几千行，一年上百万行，面板每秒的区间聚合和导出都会越来越慢。
func (s *Store) PruneBefore(cutoff float64) int64 {
	res, err := s.w.Exec("DELETE FROM requests WHERE ts < ?", cutoff)
	if err != nil {
		return 0
	}
	n, _ := res.RowsAffected()
	return n
}

// ModelItem 是上游 /v1/models 的一项。
type ModelItem struct {
	ID            string
	Name          string
	Context       sql.NullInt64
	MaxOutput     sql.NullInt64
	Efforts       string
	InputMods     string
	SupportsTools int
	SupportsImage int
	Family        string
	GoLimit       sql.NullInt64
}

// Model 是给面板的模型条目。
type Model struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Context       any      `json:"context"`
	MaxOutput     any      `json:"max_output"`
	Efforts       []string `json:"efforts"`
	InputMods     []string `json:"input_mods"`
	SupportsTools bool     `json:"supports_tools"`
	SupportsImage bool     `json:"supports_image"`
	Family        string   `json:"family"`
	GoLimit       any      `json:"go_limit"`
	FetchedAt     float64  `json:"fetched_at"`
}

// UpsertModels 把模型目录写进库。
func (s *Store) UpsertModels(items []map[string]any) int {
	now := float64(time.Now().UnixNano()) / 1e9
	n := 0
	tx, err := s.w.Begin()
	if err != nil {
		return 0
	}
	stmt, err := tx.Prepare(`INSERT INTO models
		(id,name,context,max_output,efforts,input_mods,supports_tools,
		 supports_image,family,go_limit,fetched_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET
		name=excluded.name, context=excluded.context,
		max_output=excluded.max_output, efforts=excluded.efforts,
		input_mods=excluded.input_mods, supports_tools=excluded.supports_tools,
		supports_image=excluded.supports_image, family=excluded.family,
		go_limit=excluded.go_limit, fetched_at=excluded.fetched_at`)
	if err != nil {
		_ = tx.Rollback()
		return 0
	}
	for _, m := range items {
		id, _ := m["id"].(string)
		if id == "" {
			continue
		}
		name, _ := m["name"].(string)
		if name == "" {
			name = id
		}
		caps, _ := m["capabilities"].(map[string]any)
		lim, _ := m["limit"].(map[string]any)
		modsIn, _ := m["modalities"].(map[string]any)
		list, _ := modsIn["input"].([]any)
		mods := normalizeModalities(list)
		efforts := []string{}
		if caps != nil {
			if r, ok := caps["reasoning"].(map[string]any); ok {
				if es, ok := r["effort"].([]any); ok {
					for _, e := range es {
						if s, ok := e.(string); ok {
							efforts = append(efforts, s)
						}
					}
				}
			}
		}
		tools := 0
		if caps != nil {
			if t, ok := caps["tools"].(map[string]any); ok {
				if b, ok := t["supported"].(bool); ok && b {
					tools = 1
				}
			}
		}
		image := 0
		for _, m := range mods {
			if m == "image" {
				image = 1
			}
		}
		family, _ := m["family"].(string)
		var goLimit sql.NullInt64
		if g, ok := m["go"].(map[string]any); ok {
			if u, ok := g["monthly_usage"].(map[string]any); ok {
				if f, ok := toFloat(u["go"]); ok {
					goLimit = sql.NullInt64{Int64: int64(f), Valid: true}
				}
			}
		}
		effortsJSON, _ := json.Marshal(efforts)
		if _, err := stmt.Exec(id, name, nullFloat(lim["context"]),
			nullFloat(lim["output"]), string(effortsJSON),
			strings.Join(mods, "+"), tools, image, family, goLimit, now); err == nil {
			n++
		}
	}
	_ = stmt.Close()
	// 必须立即提交：面板的 /api/models 走的是独立的只读连接，读不到未提交的
	// 事务。只标记 dirty 会让启动后的模型下拉在一段时间内是空的。
	if err := tx.Commit(); err != nil {
		return 0
	}
	return n
}

func normalizeModalities(list []any) []string {
	set := map[string]bool{}
	for _, raw := range list {
		s, _ := raw.(string)
		switch {
		case strings.HasPrefix(s, "image"):
			set["image"] = true
		case strings.HasPrefix(s, "audio"):
			set["audio"] = true
		case strings.HasPrefix(s, "video"):
			set["video"] = true
		default:
			set["text"] = true
		}
	}
	if len(set) == 0 {
		set["text"] = true
	}
	var out []string
	for _, k := range []string{"audio", "image", "text", "video"} {
		if set[k] {
			out = append(out, k)
		}
	}
	return out
}

func nullFloat(v any) sql.NullFloat64 {
	if f, ok := toFloat(v); ok {
		return sql.NullFloat64{Float64: f, Valid: true}
	}
	return sql.NullFloat64{}
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}

// Models 返回缓存的模型目录。
func (s *Store) Models() []Model {
	rows, err := s.r.Query("SELECT id,name,context,max_output,efforts,input_mods," +
		"supports_tools,supports_image,family,go_limit,fetched_at FROM models " +
		"ORDER BY family, id")
	if err != nil {
		return []Model{}
	}
	defer func() { _ = rows.Close() }()
	out := []Model{}
	for rows.Next() {
		var m Model
		var ctx, maxOut, goLimit sql.NullInt64
		var efforts, inputMods, family sql.NullString
		var tools, image int
		var fetched sql.NullFloat64
		if err := rows.Scan(&m.ID, &m.Name, &ctx, &maxOut, &efforts, &inputMods,
			&tools, &image, &family, &goLimit, &fetched); err != nil {
			continue
		}
		if ctx.Valid {
			m.Context = ctx.Int64
		}
		if maxOut.Valid {
			m.MaxOutput = maxOut.Int64
		}
		m.Efforts = []string{}
		if efforts.Valid && efforts.String != "" {
			_ = json.Unmarshal([]byte(efforts.String), &m.Efforts)
		}
		m.InputMods = []string{"text"}
		if inputMods.Valid && inputMods.String != "" {
			m.InputMods = strings.Split(inputMods.String, "+")
		}
		m.SupportsTools = tools == 1
		m.SupportsImage = image == 1
		m.Family = family.String
		if goLimit.Valid {
			m.GoLimit = goLimit.Int64
		}
		m.FetchedAt = fetched.Float64
		out = append(out, m)
	}
	return out
}

// PrevOfSID 是该会话在库里最近一条请求的摘要（给空闲过期诊断用）。
//
// 只查已提交的数据：本次请求的行还没 INSERT（诊断发生在 Begin 之前），所以
// 拿到的必然是上一轮。
//
// prompt_tokens > 0 是必须的：用户中途取消（499）或连接断掉的那一轮会留下
// prompt=0/cached=0 的行。它没有任何缓存信息，拿它当"上一轮"有两个坏处 ——
// 空闲时长会从取消那一刻算起（比真实间隔短），而 prev_c=0 又让"上轮命中多少"
// 归零，于是真正的中断后过期反而判不出来。
func (s *Store) PrevOfSID(sid string) *cachediag.PrevRecord {
	if sid == "" {
		return nil
	}
	var ts float64
	var prompt, cached int
	var agent sql.NullString
	err := s.r.QueryRow("SELECT ts, prompt_tokens, cached_tokens, agent FROM requests "+
		"WHERE sid=? AND prompt_tokens > 0 ORDER BY ts DESC LIMIT 1", sid).
		Scan(&ts, &prompt, &cached, &agent)
	if err != nil {
		return nil
	}
	return &cachediag.PrevRecord{TS: ts, Prompt: prompt, Cached: cached, Agent: agent.String}
}

// ---- 会话前缀摘要 ----

// LoadSessionPrefix 捞回最近的前缀摘要。
//
// 单条只有 ~60 字节（摘要 + sid + 长度），4096 条不过几百 KB。换成"把消息
// 本身存下来"会是几十 MB 且要序列化，所以这里只存滚动摘要。
func (s *Store) LoadSessionPrefix() ([]session.PrefixRow, error) {
	rows, err := s.r.Query("SELECT sid, n, digest FROM session_prefix " +
		"ORDER BY seen_ts DESC LIMIT 4096")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []session.PrefixRow
	for rows.Next() {
		var r session.PrefixRow
		if err := rows.Scan(&r.SID, &r.N, &r.Digest); err == nil {
			out = append(out, r)
		}
	}
	return out, nil
}

var spWrites, cpWrites int64

// SaveSessionPrefix 记下"某段前缀属于哪个会话"。调用频率很低：只在会话第一次
// 成形（或重启后第一次认回）时写一次，不是每轮都写。
func (s *Store) SaveSessionPrefix(sid string, n int, digest string) {
	if _, err := s.w.Exec("INSERT OR REPLACE INTO session_prefix(digest,sid,n,seen_ts) "+
		"VALUES(?,?,?,?)", digest, sid, n, float64(time.Now().UnixNano())/1e9); err != nil {
		fmt.Fprintf(os.Stderr, "[proxy] 会话前缀写入失败: %v\n", err)
		return
	}
	s.mu.Lock()
	spWrites++
	needTrim := spWrites%256 == 0
	s.mu.Unlock()
	if needTrim {
		_, _ = s.w.Exec("DELETE FROM session_prefix WHERE digest NOT IN " +
			"(SELECT digest FROM session_prefix ORDER BY seen_ts DESC LIMIT 4096)")
	}
}

// LoadConvPrefix 捞回 conv 模式各会话的上一轮历史摘要。
func (s *Store) LoadConvPrefix() ([]session.PrefixRow, error) {
	rows, err := s.r.Query("SELECT sid, n, digest FROM conv_prefix " +
		"ORDER BY seen_ts DESC LIMIT 4096")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []session.PrefixRow
	for rows.Next() {
		var r session.PrefixRow
		if err := rows.Scan(&r.SID, &r.N, &r.Digest); err == nil {
			out = append(out, r)
		}
	}
	return out, nil
}

// SaveConvPrefix 写回某个 conv 会话的最新历史摘要。
//
// 调用频率受 session.ConvSaveStep 约束：每涨 16 条消息才写一次，不是每轮都写。
func (s *Store) SaveConvPrefix(sid string, n int, digest string) {
	if _, err := s.w.Exec("INSERT OR REPLACE INTO conv_prefix(sid,n,digest,seen_ts) "+
		"VALUES(?,?,?,?)", sid, n, digest, float64(time.Now().UnixNano())/1e9); err != nil {
		fmt.Fprintf(os.Stderr, "[proxy] conv 会话摘要写入失败: %v\n", err)
		return
	}
	s.mu.Lock()
	cpWrites++
	needTrim := cpWrites%256 == 0
	s.mu.Unlock()
	if needTrim {
		_, _ = s.w.Exec("DELETE FROM conv_prefix WHERE sid NOT IN " +
			"(SELECT sid FROM conv_prefix ORDER BY seen_ts DESC LIMIT 4096)")
	}
}

// ---- key 状态 ----

// LoadKeyStates 恢复上次运行的判定结果。
func (s *Store) LoadKeyStates() []keypool.DumpState {
	rows, err := s.r.Query("SELECT kid,label,state,until,fails,last_error,last_status FROM keys")
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []keypool.DumpState
	for rows.Next() {
		var d keypool.DumpState
		var label, state, errText sql.NullString
		var until sql.NullFloat64
		var fails, status sql.NullInt64
		if err := rows.Scan(&d.Kid, &label, &state, &until, &fails, &errText, &status); err != nil {
			continue
		}
		d.Label, d.State = label.String, state.String
		d.Until, d.Fails = until.Float64, int(fails.Int64)
		d.LastError, d.LastStatus = errText.String, int(status.Int64)
		out = append(out, d)
	}
	return out
}

// SaveKeyStates 整表覆盖写入。key 数量是个位数，简单比增量可靠。
func (s *Store) SaveKeyStates(rows []keypool.DumpState) {
	now := float64(time.Now().UnixNano()) / 1e9
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.w.Begin()
	if err != nil {
		fmt.Fprintf(os.Stderr, "[proxy] key 状态持久化失败: %v\n", err)
		return
	}
	if _, err := tx.Exec("DELETE FROM keys"); err != nil {
		_ = tx.Rollback()
		return
	}
	stmt, err := tx.Prepare("INSERT INTO keys (kid,label,state,until,fails," +
		"last_error,last_status,updated_at) VALUES (?,?,?,?,?,?,?,?)")
	if err != nil {
		_ = tx.Rollback()
		return
	}
	for _, r := range rows {
		if r.Kid == "" {
			continue
		}
		msg := r.LastError
		if len(msg) > 200 {
			msg = msg[:200]
		}
		_, _ = stmt.Exec(r.Kid, r.Label, r.State, r.Until, r.Fails, msg, r.LastStatus, now)
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		fmt.Fprintf(os.Stderr, "[proxy] key 状态持久化失败: %v\n", err)
	}
}
