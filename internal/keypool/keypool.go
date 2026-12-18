// Package keypool 管理多个上游 key 的选择与淘汰。
package keypool

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Mode 决定多 key 怎么分摊。
type Mode string

const (
	// ModeSerial 串行：按配置顺序永远先用第一个，额度用完才轮到下一个。
	// 好处是账单集中、容易算清“这个月用了几个号”；坏处是后面的 key 平时闲置。
	ModeSerial Mode = "serial"
	// ModeBalance 负载均衡：按会话 id 做**加权** rendezvous 哈希，同一个会话
	// 尽量落在同一个 key 上。这一点是硬要求，不是优化：上游是**前缀缓存**，
	// 同一个会话中途换 key 等于换了一份缓存，命中率会从 95% 掉到 0，
	// 费用涨 5~25 倍。所以不能用纯轮询。
	//
	// 权重让余额不同的 key 按比例分摊：权重 40 与 100 意味着前者只该承接约
	// 28.6% 的会话。没有权重时（都为 1）选到的 key 与老版本逐位一致。
	ModeBalance Mode = "balance"
)

// 状态机取值。
const (
	StateActive    = "active"    // 可用
	StateCooling   = "cooling"   // 偶发限流，短冷却后自动回到可用
	StateExhausted = "exhausted" // 额度用完，长冷却后自动回到可用（再失败就翻倍）
	StateInvalid   = "invalid"   // 401/403，key 本身有问题
	StateDisabled  = "disabled"  // 面板手动停用，不会自动恢复
)

// quotaHints 出现在上游错误体里说明“这个 key 的额度/余额用完了”，而不是
// 偶发限流。区分很重要：偶发限流等几十秒就该恢复，额度用完要等一整个
// 计费周期，用同一个冷却时长要么恢复太慢，要么把每次请求都撞一遍 402。
var quotaHints = []string{"quota", "insufficient", "balance", "credit", "exhaust",
	"payment required", "out of credit", "no credit",
	"额度", "余额", "欠费", "用尽", "超出"}

// label 里允许的字符。太宽松会把 key 本身误判成 label。
var labelRe = regexp.MustCompile(`^[A-Za-z0-9_.\-]{1,32}$`)

// LooksLikeQuota 判断上游错误是不是额度类问题。
func LooksLikeQuota(msg string) bool {
	m := strings.ToLower(msg)
	for _, h := range quotaHints {
		if strings.Contains(m, h) {
			return true
		}
	}
	return false
}

// SplitSpecs 把 UPSTREAM_API_KEYS 拆成 [(label, key)]。
//
// 支持两种写法，用逗号或换行分隔：
//
//	oc_sk_aaaa, oc_sk_bbbb
//	main=oc_sk_aaaa, backup=oc_sk_bbbb
//
// 为什么 label 判定这么小心：key 是 base64 风格的，结尾常有 "="。
// oc_sk_abc== 如果按第一个 "=" 切，会得到 label="oc_sk_abc"、key="="，
// 然后每一次请求都 401，而错误信息只说是 key 无效 —— 用户完全看不出是
// 自己那一行写法的锅。所以只在“前缀像标签（且不像 key 的开头）、后半段
// >= 8 字符、后半段不以 = 开头”时才当作 label=key。
func SplitSpecs(raw string) []Spec {
	out, _ := SplitSpecsWarn(raw)
	return out
}

// SplitSpecsWarn 同 SplitSpecs，但把权重写法的错误一并返回。
//
// 权重写错必须报出来：用户以为配了 40/100 分流，实际按 1/1 平分，
// 余额还是会被烧穿 —— 这种错静默吞掉最难查。
func SplitSpecsWarn(raw string) ([]Spec, []string) {
	var out []Spec
	var warns []string
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r'
	}) {
		item := strings.TrimSpace(part)
		if item == "" {
			continue
		}
		label, key := "", item
		if idx := strings.Index(item, "="); idx >= 0 {
			cand := strings.TrimSpace(item[:idx])
			rest := strings.TrimSpace(item[idx+1:])
			lower := strings.ToLower(cand)
			looksKeyish := strings.HasPrefix(lower, "oc_sk") ||
				strings.HasPrefix(lower, "sk-") || strings.HasPrefix(lower, "sk_")
			if labelRe.MatchString(cand) && len(rest) >= 8 && !looksKeyish &&
				!strings.HasPrefix(rest, "=") {
				label, key = cand, rest
			}
		}
		weight, disabled := 0.0, false
		// 权重写法: key|w 或 key|w%。用最后一个竖线切 —— key 本身是 bearer
		// token（sk-... / oc_sk_...），正常不含 '|'。不写权重不算错。
		// 写 0 表示“先不给这个 key 流量”（停用），不是“非法权重”——
		// 按旧逻辑 0 会被当成等权 1，和意图正好相反。
		if i := strings.LastIndex(key, "|"); i > 0 {
			wraw := strings.TrimSuffix(strings.TrimSpace(key[i+1:]), "%")
			if w, err := strconv.ParseFloat(strings.TrimSpace(wraw), 64); err == nil &&
				w >= 0 && w <= 1000 {
				key = strings.TrimSpace(key[:i])
				if w == 0 {
					disabled = true
				} else {
					weight = w
				}
			} else {
				warns = append(warns, fmt.Sprintf(
					"key %q 的权重 %q 无效 (应为 0~1000 的数: 0=停用, 省略=1), 该项按等权处理",
					mask(strings.TrimSpace(key[:i])), key[i+1:]))
				key = strings.TrimSpace(key[:i])
			}
		}
		if key != "" {
			out = append(out, Spec{Label: label, Key: key, Weight: weight, Disabled: disabled})
		}
	}
	return out, warns
}

// Spec 是一条原始配置。
type Spec struct {
	Label string
	Key   string
	// Weight 是相对权重（balance 模式生效）：按余额给不同 key 分摊会话。
	// 0 或省略都表示 1（等权），所以老配置不用改。
	Weight float64
	// Disabled 由 `key|0` 语法置位：配置里显式停用，初态就是 disabled，
	// 不会参与选 key（serial / balance 都适用），面板上仍可手动启用。
	Disabled bool
}

// Kid 由 key 的哈希前 8 位构成 —— 面板、指标库、过滤参数都用它，明文 key
// 只活在内存里。
func Kid(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "key_" + hex.EncodeToString(sum[:])[:8]
}

// Entry 是一个上游 key 的运行时状态。
//
// 冷却到期不是直接置回 active，而是“可用但待验证”：Available() 放行一次，
// 成功才真正转 active，失败则按更长的冷却再来一遍。这样额度恢复的那一刻
// 不会把并发请求全砸在同一次试探上。
type Entry struct {
	Key         string  `json:"-"`
	Label       string  `json:"label"`
	Kid         string  `json:"kid"`
	State       string  `json:"state"`
	Until       float64 `json:"until"`
	Fails       int     `json:"fails"`
	LastError   string  `json:"last_error"`
	LastStatus  int     `json:"last_status"`
	LastUsed    float64 `json:"last_used"`
	lastUsedAt  time.Time
	MaskedValue string `json:"masked"`
	// Weight 是分摊权重（相对值），serial 模式不参与计算。
	Weight float64 `json:"weight"`
}

// NewEntry 造一个可用状态的条目。
func NewEntry(key, label string, weight float64) *Entry {
	if label == "" {
		label = mask(key)
	}
	if weight <= 0 {
		weight = 1
	}
	e := &Entry{Key: key, Label: label, Kid: Kid(key), State: StateActive,
		Weight: weight}
	e.MaskedValue = mask(key)
	return e
}

func mask(key string) string {
	if len(key) < 12 {
		if len(key) > 4 {
			return "…" + key[len(key)-4:]
		}
		return "…" + key
	}
	return key[:6] + "…" + key[len(key)-4:]
}

// Available 判断现在能不能用这个 key。
func (e *Entry) Available() bool { return e.AvailableAt(time.Now()) }

func (e *Entry) AvailableAt(now time.Time) bool {
	switch e.State {
	case StateActive:
		return true
	case StateDisabled:
		return false
	}
	return float64(now.UnixNano())/1e9 >= e.Until
}

// StateLabel 是给人看的状态文字。冷却到期但还没验证时显示“待验证”。
func (e *Entry) StateLabel() string { return e.StateLabelAt(time.Now()) }

func (e *Entry) StateLabelAt(now time.Time) string {
	if (e.State == StateCooling || e.State == StateExhausted || e.State == StateInvalid) &&
		float64(now.UnixNano())/1e9 >= e.Until {
		return "待验证"
	}
	switch e.State {
	case StateActive:
		return "可用"
	case StateCooling:
		return "限流冷却"
	case StateExhausted:
		return "额度耗尽"
	case StateInvalid:
		return "无效"
	case StateDisabled:
		return "已停用"
	}
	return e.State
}

// View 是给面板 / 持久化用的视图，不含明文 key。
type View struct {
	Kid          string  `json:"kid"`
	Label        string  `json:"label"`
	Masked       string  `json:"masked"`
	State        string  `json:"state"`
	StateLabel   string  `json:"state_label"`
	Available    bool    `json:"available"`
	RetryInS     int     `json:"retry_in_s"`
	Until        float64 `json:"until"`
	Fails        int     `json:"fails"`
	LastStatus   int     `json:"last_status"`
	LastError    string  `json:"last_error"`
	LastUsed     float64 `json:"last_used"`
	Total        int     `json:"total"`
	OK           int     `json:"ok"`
	OutputTokens int     `json:"output_tokens"`
	CacheRate    float64 `json:"cache_rate"`
	AllowanceUSD float64 `json:"allowance_usd"`
	LastTS       float64 `json:"last_ts"`
	Weight       float64 `json:"weight"`
	// Share 是期望承接占比（weight / 全部权重之和），面板拿它跟实际请求占比
	// 对照，一眼能看出"配的是 28.6%、实际跑成 40%"。
	Share float64 `json:"share"`
}

func (e *Entry) view(now time.Time) View {
	secs := float64(now.UnixNano()) / 1e9
	left := 0
	if e.Until > secs {
		left = int(e.Until - secs)
	}
	return View{
		Kid: e.Kid, Label: e.Label, Masked: e.MaskedValue, State: e.State,
		StateLabel: e.StateLabelAt(now), Available: e.AvailableAt(now),
		RetryInS: left, Until: e.Until, Fails: e.Fails,
		LastStatus: e.LastStatus, LastError: e.LastError, LastUsed: e.LastUsed,
		Weight: e.Weight,
	}
}

// Pool 是多 key 选择与淘汰的核心。
//
// 淘汰靠上游的判决（401/402/403/429），不猜：
//   - 405/5xx/网络错误不算 key 的锅，不动状态 —— 否则上游抖一下就把所有 key
//     判死，明明还能用的号被锁住。
//   - 429 但错误体里没有额度字样 -> 短冷却（偶发限流）
//   - 402 / 带额度字样的 429 -> 长冷却（等计费周期重置）
//   - 401 / 不带额度字样的 403 -> 判无效，长冷却后允许再试一次
type Pool struct {
	MaxAttempts   int
	CoolBase      float64
	CoolMax       float64
	ExhaustBase   float64
	ExhaustMax    float64
	InvalidPeriod float64

	mu       sync.Mutex
	mode     Mode
	entries  []*Entry
	rr       int
	onChange func([]DumpState)
}

// New 造一个池。mode 非法时按 serial 处理并返回提示。
func New(specs []Spec, mode string) (*Pool, string) {
	warn := ""
	m := Mode(strings.ToLower(strings.TrimSpace(mode)))
	if m != ModeSerial && m != ModeBalance {
		warn = fmt.Sprintf("UPSTREAM_KEY_MODE=%q 无效 (应为 serial/balance), 按 serial 处理", mode)
		m = ModeSerial
	}
	p := &Pool{
		MaxAttempts:   3,
		CoolBase:      20,
		CoolMax:       600,
		ExhaustBase:   900,
		ExhaustMax:    6 * 3600,
		InvalidPeriod: 6 * 3600,
		mode:          m,
	}
	seen := map[string]bool{}
	for i, s := range specs {
		if seen[s.Key] {
			continue // 同一个 key 写两遍只算一个，否则轮换会自欺欺人
		}
		seen[s.Key] = true
		label := s.Label
		if label == "" {
			label = "key" + strconv.Itoa(i+1)
		}
		e := NewEntry(s.Key, label, s.Weight)
		if s.Disabled {
			// Weight 留 0 而不是 1：面板/横幅才能显示“权重 0、期望 0%”。
			// 之后在面板手动启用时由 SetState 补回 1（见下）。
			e.State, e.Weight = StateDisabled, 0
		}
		p.entries = append(p.entries, e)
	}
	return p, warn
}

// Build 从 (多 key 串, 单 key) 组装池子。
//
// 优先级：UPSTREAM_API_KEYS 里列了就用它；没列才退回单个 UPSTREAM_API_KEY。
// 这样老配置的行为一字不变，新配置也不用为了多 key 去删老变量。
func Build(multi, single, mode string) (*Pool, string) {
	specs, warns := SplitSpecsWarn(multi)
	if len(specs) == 0 {
		if s := strings.TrimSpace(single); s != "" {
			specs = []Spec{{Key: s}}
		}
	}
	p, warn := New(specs, mode)
	if len(warns) > 0 {
		if warn != "" {
			warn += "; "
		}
		warn += strings.Join(warns, "; ")
	}
	return p, warn
}

func (p *Pool) Len() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.entries)
}

// Mode 返回生效的模式。
func (p *Pool) Mode() Mode {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.mode
}

// ByKid 按 kid 找条目。
func (p *Pool) ByKid(kid string) *Entry {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, e := range p.entries {
		if e.Kid == kid {
			return e
		}
	}
	return nil
}

// Pick 挑一个可用 key；全部淘汰时返回 nil。
func (p *Pool) Pick(sid string, exclude map[string]bool) *Entry {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pickLocked(sid, exclude, time.Now())
}

func (p *Pool) pickLocked(sid string, exclude map[string]bool, now time.Time) *Entry {
	var cands []*Entry
	for _, e := range p.entries {
		if exclude != nil && exclude[e.Kid] {
			continue
		}
		if e.AvailableAt(now) {
			cands = append(cands, e)
		}
	}
	if len(cands) == 0 {
		return nil
	}
	if p.mode == ModeSerial {
		return cands[0] // 配置顺序即优先级
	}
	if sid != "" {
		// 加权 rendezvous（HRW）：每个 key 对同一会话算一个分数，取最高分。
		//
		//   h = 哈希(key|sid) / 2^64  ∈ (0,1)
		//   score = ln(h) / weight
		//
		// 这是标准做法：h 在 (0,1) 均匀分布时，key i 胜出的概率正好是
		// w_i / Σw，而少一个 key 或改权重时只有"本该变"的会话迁移，其余
		// 原地不动 —— 取模做不到这一点。权重都为 1 时 ln 单调，选出的 key
		// 与老版本完全一致。
		var best *Entry
		var bestScore float64
		for _, e := range cands {
			sum := sha256.Sum256([]byte(e.Kid + "|" + sid))
			u := uint64(sum[0])<<56 | uint64(sum[1])<<48 | uint64(sum[2])<<40 |
				uint64(sum[3])<<32 | uint64(sum[4])<<24 | uint64(sum[5])<<16 |
				uint64(sum[6])<<8 | uint64(sum[7])
			h := float64(u) / 18446744073709551616.0 // 2^64
			if h <= 0 {
				h = 1.0 / 18446744073709551616.0
			}
			w := e.Weight
			if w <= 0 {
				w = 1
			}
			score := math.Log(h) / w
			if best == nil || score > bestScore {
				best, bestScore = e, score
			}
		}
		return best
	}
	e := cands[p.rr%len(cands)]
	p.rr = (p.rr + 1) % len(cands)
	return e
}

// Backoff 指数退避，但指数本身封顶。
//
// 不封顶的话 fails 涨到 1000 以上时 2^(fails-1) 是个超大整数，乘 float 会
// 溢出。虽然那个量级现实中到不了，但一行 min() 就能让它变成“永远到不了”。
func Backoff(base, cap float64, fails int) float64 {
	exp := fails - 1
	if exp < 0 {
		exp = 0
	}
	if exp > 16 {
		exp = 16
	}
	v := base * float64(int64(1)<<uint(exp))
	if v > cap {
		return cap
	}
	return v
}

// Report 把上游判决记到 key 上，返回新状态（未变动时返回空串）。
//
// 只处理能归因到 key 的状态码；其余一律不动，避免误杀。
func (p *Pool) Report(e *Entry, status int, errText string) string {
	if e == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	secs := float64(now.UnixNano()) / 1e9
	// 手动停用是用户的明确意图，不能被在飞请求的回报撤销：正在跑的请求
	// 结束时无论是成功还是 401/429，都不能把 disabled 改成 active/invalid。
	if e.State == StateDisabled {
		if status >= 200 && status < 300 {
			e.LastUsed = secs
		}
		return StateDisabled
	}
	e.LastStatus = status
	if status >= 200 && status < 300 {
		changed := e.State != StateActive || e.Fails != 0
		if changed {
			e.State, e.Until, e.Fails = StateActive, 0, 0
		}
		e.LastUsed = secs
		e.LastError = ""
		// 只在状态真的变了才落库。成功请求是热路径，每次都写一次 keys 表
		// 等于给每个请求加一次 DELETE+INSERT —— 状态没变时那是纯浪费。
		if changed {
			p.notifyLocked()
		}
		return StateActive
	}
	switch status {
	case 401, 402, 403, 429:
	default:
		return ""
	}
	e.Fails++
	if errText == "" {
		errText = fmt.Sprintf("HTTP %d", status)
	}
	if len(errText) > 200 {
		errText = errText[:200]
	}
	e.LastError = errText
	switch {
	case status == 402 || LooksLikeQuota(errText):
		e.State = StateExhausted
		e.Until = secs + Backoff(p.ExhaustBase, p.ExhaustMax, e.Fails)
	case status == 429:
		e.State = StateCooling
		e.Until = secs + Backoff(p.CoolBase, p.CoolMax, e.Fails)
	default: // 401 / 403 且不像额度问题
		e.State = StateInvalid
		e.Until = secs + p.InvalidPeriod
	}
	p.notifyLocked()
	return e.State
}

// ErrUnknownAction 表示面板传来的动作不认识。
var ErrUnknownAction = errors.New("unknown action")

// SetState 面板手动启用/停用。找不到 key 返回 (nil, nil)。
func (p *Pool) SetState(kid, action string) (*Entry, error) {
	e := p.ByKid(kid)
	if e == nil {
		return nil, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch action {
	case "disable":
		e.State, e.Until = StateDisabled, 0
	case "enable":
		e.State, e.Until, e.Fails = StateActive, 0, 0
		e.LastError = ""
		if e.Weight <= 0 {
			// 配置成 `key|0` 停用的条目没有有效权重；手动启用后按等权 1 参与，
			// 否则 pickLocked 与 Snapshot 对 0 的兜底会不一致。
			e.Weight = 1
		}
	default:
		return nil, ErrUnknownAction
	}
	p.notifyLocked()
	return e, nil
}

// SetOnChange 设置状态变化的回调（持久化用）。
//
// 回调收到的是**已经在锁内算好的**快照，而不是让回调自己去 Dump() —— 后者
// 会在持有池锁的情况下再去取同一把锁，直接死锁。Python 版靠 RLock 容忍了
// 这种重入，Go 的 sync.Mutex 不容忍，所以把数据传出去而不是把锁交出去。
func (p *Pool) SetOnChange(fn func([]DumpState)) {
	p.mu.Lock()
	p.onChange = fn
	p.mu.Unlock()
}

func (p *Pool) notifyLocked() {
	if p.onChange == nil {
		return
	}
	p.onChange(p.dumpLocked())
}

func (p *Pool) dumpLocked() []DumpState {
	out := make([]DumpState, 0, len(p.entries))
	for _, e := range p.entries {
		out = append(out, DumpState{Kid: e.Kid, Label: e.Label, State: e.State,
			Until: e.Until, Fails: e.Fails, LastError: e.LastError,
			LastStatus: e.LastStatus})
	}
	return out
}

// MaxAttemptsForRequest 是单次请求最多换几个 key。
func (p *Pool) MaxAttemptsForRequest() int {
	n := p.Len()
	if n > p.MaxAttempts {
		n = p.MaxAttempts
	}
	if n < 1 {
		n = 1
	}
	return n
}

// ExhaustedMessage 汇总每个 key 为什么不可用，直接给客户端看。
func (p *Pool) ExhaustedMessage() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	secs := float64(now.UnixNano()) / 1e9
	var parts []string
	for _, e := range p.entries {
		var why string
		switch {
		case e.State == StateDisabled:
			why = "已停用"
		case e.AvailableAt(now):
			why = "可用"
		default:
			left := int(e.Until - secs)
			if left < 0 {
				left = 0
			}
			why = fmt.Sprintf("%s, %d 秒后重试", e.StateLabelAt(now), left)
		}
		parts = append(parts, fmt.Sprintf("%s(%s)", e.Label, why))
	}
	detail := "未配置任何 key"
	if len(parts) > 0 {
		detail = strings.Join(parts, ", ")
	}
	return "all upstream keys are unavailable: " + detail +
		" -- check the key status panel, or enable one manually"
}

// Weighted 报告当前配置里的权重是否真的存在差异（面板/横幅据此决定要不要
// 说“按权重分摊”）。全部都相等 —— 哪怕都写成 40 —— 或只剩一个参与分流的
// key，都算等权；`key|0` 配置停用的条目不参与判断。
func (p *Pool) Weighted() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	var first float64
	n := 0
	for _, e := range p.entries {
		if e.State == StateDisabled {
			continue
		}
		w := e.Weight
		if w <= 0 {
			w = 1
		}
		if n == 0 {
			first = w
		} else if w != first {
			return true
		}
		n++
	}
	return false
}

// Snapshot 返回所有 key 的面板视图。
func (p *Pool) Snapshot() []View {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	out := make([]View, 0, len(p.entries))
	// 权重 <=0 的只有 `key|0` 配置停用的条目（NewEntry 已把其它 0 归一为 1）：
	// 它们不参与分母，期望占比记 0；分母为 0 时不做除法（防 NaN）。
	sum := 0.0
	for _, e := range p.entries {
		if e.Weight > 0 {
			sum += e.Weight
		}
	}
	for _, e := range p.entries {
		v := e.view(now)
		if sum > 0 && e.Weight > 0 {
			v.Share = e.Weight / sum
		}
		out = append(out, v)
	}
	return out
}

// DumpState 是持久化用的精简视图。
type DumpState struct {
	Kid        string  `json:"kid"`
	Label      string  `json:"label"`
	State      string  `json:"state"`
	Until      float64 `json:"until"`
	Fails      int     `json:"fails"`
	LastError  string  `json:"last_error"`
	LastStatus int     `json:"last_status"`
}

// Dump 导出全部状态（给持久化）。
func (p *Pool) Dump() []DumpState {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.dumpLocked()
}

// LoadState 恢复上次运行的判定结果，返回恢复了几条。
//
// 重启不该让一个已经被上游判无效的 key 立刻复活 —— 否则每次重启都要把所有
// 坏 key 重新撞一遍 401，日志里全是噪声。冷却到期的会自然变回“待验证”。
func (p *Pool) LoadState(rows []DumpState) int {
	byKid := map[string]DumpState{}
	for _, r := range rows {
		if r.Kid != "" {
			byKid[r.Kid] = r
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, e := range p.entries {
		r, ok := byKid[e.Kid]
		if !ok {
			continue
		}
		switch r.State {
		case StateActive, StateCooling, StateExhausted, StateInvalid, StateDisabled:
		default:
			continue
		}
		e.State = r.State
		e.Until = r.Until
		e.Fails = r.Fails
		e.LastError = r.LastError
		e.LastStatus = r.LastStatus
		n++
	}
	return n
}
