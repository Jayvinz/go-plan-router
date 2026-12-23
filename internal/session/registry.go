package session

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Mode 是缓存命名空间的定键方式。
type Mode string

const (
	// ModeConv 按客户端的 X-Conversation-ID 定键：纯函数，重启不失忆，历史
	// 中段改写也不换键。没有这个头的客户端退回 ModePrefix。
	ModeConv Mode = "conv"
	// ModePrefix 是"指纹即键"的老行为：按消息指纹找最长公共前缀。
	ModePrefix Mode = "prefix"
	// ModeFirstUser 只按前三条消息定键，适合"每轮都重写历史"的客户端。
	ModeFirstUser Mode = "first-user"
	// ModeOff 每次新键，只用于对照实验。
	ModeOff Mode = "off"
)

// PrefixRow 是一行持久化的前缀摘要。
type PrefixRow struct {
	SID    string
	N      int
	Digest string
}

// Spool 是前缀摘要的持久化接口（实际由 store 实现）。
//
// 没有它也能正常工作，只是重启后认不回会话。
type Spool interface {
	LoadSessionPrefix() ([]PrefixRow, error)
	SaveSessionPrefix(sid string, n int, digest string)
	LoadConvPrefix() ([]PrefixRow, error)
	SaveConvPrefix(sid string, n int, digest string)
}

type record struct {
	sig []string
	sid string
	dig string
}

type durableMark struct {
	sid string
	n   int
}

type convMark struct {
	n   int
	dig string
}

// Registry 维护"消息前缀 -> 会话 id"的映射。
//
// 性能：原实现每请求在全局锁内线性扫全部记录，1024 条时单次 0.17ms，锁内
// 排队后放大到 2.69ms（实测）。改为按首消息哈希分桶：前缀链的第一条消息
// 必然相同才能匹配成功，所以只需扫同桶候选。
type Registry struct {
	mode  Mode
	mu    sync.Mutex
	max   int
	strip bool
	spool Spool

	records []record
	buckets map[string][]int

	durable     map[string]durableMark
	convDurable map[string]convMark

	newSessions int
	reused      int
	recovered   int
	// firstSeen 只在 ModeFirstUser 下用来区分“首发”与“续轮”，有界，
	// 超出后随便淘汰一条（只是统计口径，不影响会话键本身）。
	firstSeen map[string]struct{}

	sigMu    sync.RWMutex
	sigCache map[string]string
	sigOrder []string
	sigCap   int

	offSeq atomic.Uint64
}

// ConvSaveStep：攒够这么多条消息才重算一次全量摘要。每轮都算的话，500 条的
// 长会话就是每请求 500 次 sha256 —— 它的产出只在“重启后”才被用到，不值得
// 每轮付。
const ConvSaveStep = 16

// NewRegistry 造一个注册表。spool 可以为 nil。
func NewRegistry(mode Mode, maxEntries int, strip bool, spool Spool) *Registry {
	if maxEntries < 16 {
		maxEntries = 16
	}
	r := &Registry{
		mode: mode, max: maxEntries, strip: strip, spool: spool,
		buckets:     map[string][]int{},
		durable:     map[string]durableMark{},
		convDurable: map[string]convMark{},
		firstSeen:   map[string]struct{}{},
		sigCache:    map[string]string{},
		sigCap:      20000,
	}
	if spool != nil {
		// 恢复失败只能退化成“重启就忘”，不能挡启动。
		if rows, err := spool.LoadSessionPrefix(); err == nil {
			for _, row := range rows {
				r.durable[row.Digest] = durableMark{sid: row.SID, n: row.N}
			}
		} else {
			fmt.Fprintf(os.Stderr, "[proxy] 会话前缀恢复失败, 忽略: %v\n", err)
		}
		if rows, err := spool.LoadConvPrefix(); err == nil {
			for _, row := range rows {
				r.convDurable[row.SID] = convMark{n: row.N, dig: row.Digest}
			}
		} else {
			fmt.Fprintf(os.Stderr, "[proxy] conv 会话摘要恢复失败, 忽略: %v\n", err)
		}
	}
	return r
}

// Mode 返回当前模式。
func (r *Registry) Mode() Mode { return r.mode }

// strip 关闭归一化时置空实现（配合 --no-strip）。
func (r *Registry) sigOf(m map[string]any) string {
	c := m["content"]
	size := 0
	if s, ok := c.(string); ok {
		size = len(s)
	}
	// 超大单条消息（多为 base64 图片）直接算，不进缓存键 —— 一张 500KB 的
	// 截图就是一条 500KB 的键，图片多的会话能把常驻内存顶到 GB 级。
	if size > (256 << 10) {
		return MsgSignature(m, r.strip)
	}
	var contentKey string
	if s, ok := c.(string); ok {
		contentKey = s
	} else {
		contentKey = jsonCompact(orNil(c))
	}
	// 超过 1KB 的内容统一换成摘要进缓存键，字符串和列表一样处理：缓存上限
	// 20,000 条，若原样进键，每条约 64KB 时最坏能占 1.3GB，而诊断器还另有
	// 一份 Registry。换成 32 字节十六进制摘要后最坏只有几十 MB。
	if len(contentKey) > (1 << 10) {
		contentKey = "sha:" + SHA(contentKey, 32)
	}
	var tcKey string
	if tc := m["tool_calls"]; tc != nil {
		if l, ok := tc.([]any); ok && len(l) == 0 {
			tcKey = ""
		} else {
			tcKey = jsonCompact(tc)
			// 工具调用参数（尤其带大段 JSON 的）同样会很大，按同一规则收敛。
			if len(tcKey) > (1 << 10) {
				tcKey = "sha:" + SHA(tcKey, 32)
			}
		}
	}
	// 键必须覆盖 MsgSignature 用到的全部字段，否则 role+content 相同但
	// tool_calls/tool_call_id 不同的消息会被误判为同一条，导致会话 id 串号。
	parts := []string{
		asString(m["role"]),
		fmt.Sprintf("%d", size),
		contentKey,
		tcKey,
		asString(m["tool_call_id"]),
		asString(m["name"]),
	}
	key := strings.Join(parts, "\x1e")
	r.sigMu.RLock()
	if v, ok := r.sigCache[key]; ok {
		r.sigMu.RUnlock()
		return v
	}
	r.sigMu.RUnlock()
	v := MsgSignature(m, r.strip)
	r.sigMu.Lock()
	defer r.sigMu.Unlock()
	if got, ok := r.sigCache[key]; ok {
		return got
	}
	r.sigCache[key] = v
	r.sigOrder = append(r.sigOrder, key)
	if len(r.sigOrder) > r.sigCap {
		n := r.sigCap / 4
		drop := r.sigOrder[:n]
		r.sigOrder = r.sigOrder[n:]
		for _, k := range drop {
			delete(r.sigCache, k)
		}
	}
	return v
}

func orNil(v any) any {
	if v == nil {
		return nil
	}
	return v
}

// BuildSig 把消息列表压成指纹元组。
func (r *Registry) BuildSig(messages []any) []string {
	out := make([]string, 0, len(messages))
	for _, raw := range messages {
		if m, ok := raw.(map[string]any); ok {
			out = append(out, r.sigOf(m))
		}
	}
	return out
}

// Resolve 定键。返回 (会话 id, 前缀匹配条数)。
//
// 会话 ID 必须跨模型稳定：同一对话切换模型时，前缀仍应复用。因此 model 不
// 参与指纹，只在完全空消息时用于兜底。
func (r *Registry) Resolve(sig []string, model, affinity string) (string, int) {
	switch r.mode {
	case ModeFirstUser:
		head := sig
		if len(head) > 3 {
			head = head[:3]
		}
		if len(head) == 0 {
			return "ses_" + SHA("empty:"+model, 32), 0
		}
		sid := "ses_" + SHA("first:"+strings.Join(head, "|"), 32)
		r.mu.Lock()
		if _, seen := r.firstSeen[sid]; seen {
			r.reused++
		} else {
			r.newSessions++
			if len(r.firstSeen) >= 4096 {
				for k := range r.firstSeen {
					delete(r.firstSeen, k)
					break
				}
			}
			r.firstSeen[sid] = struct{}{}
		}
		r.mu.Unlock()
		return sid, len(head)
	case ModeOff:
		r.mu.Lock()
		r.newSessions++
		r.mu.Unlock()
		// 加一个自增序号：Windows 的时钟粒度可以粗到 15ms，只靠时间会在同一
		// 刻度内算出同一个键，"每次新键"的语义就丢了。
		seq := r.offSeq.Add(1)
		return "ses_" + SHA(fmt.Sprintf("%d#%d#%s", time.Now().UnixNano(), seq, model), 32), 0
	case ModePrefix:
		return r.resolvePrefix(sig, model, true)
	}
	// ModeConv
	if affinity == "" {
		// 没带这个头的客户端（原生 opencode / curl / 测试）：走指纹前缀，
		// 并且**保持落盘** —— 这样它们重启后也能把同一个会话说回来。
		return r.resolvePrefix(sig, model, true)
	}
	// 键由 header 决定，重启本来就不变，所以**身份**不需要落盘。
	// 落下的是另一份东西：上一轮的历史摘要，见 convTouch。
	_, mlen := r.resolvePrefix(sig, model, false)
	sid := "ses_" + SHA("conv:"+affinity, 32)
	stale := false
	if mlen == 0 && len(sig) > 0 {
		mlen, stale = r.convMatch(sid, sig)
	}
	r.convTouch(sid, sig, stale)
	return sid, mlen
}

func (r *Registry) resolvePrefix(sig []string, model string, persist bool) (string, int) {
	if len(sig) == 0 {
		return "ses_" + SHA("empty:"+model, 32), 0
	}
	head := sig[0]
	r.mu.Lock()
	defer r.mu.Unlock()

	bestPos, bestK := -1, 0
	for _, pos := range r.buckets[head] {
		if pos >= len(r.records) {
			continue
		}
		rs := r.records[pos].sig
		k := len(rs)
		if len(sig) < k {
			k = len(sig)
		}
		if k > bestK && equalPrefix(rs, sig, k) {
			bestK, bestPos = k, pos
		}
	}
	if bestPos >= 0 {
		rec := r.records[bestPos]
		// 只保留更长的那个前缀，并刷新 LRU 位置
		if len(sig) >= len(rec.sig) {
			anchor := ""
			dig := rec.dig
			if len(sig) > len(rec.sig) {
				for i := len(rec.sig); i < len(sig); i++ {
					dig = ChainStep(dig, sig[i])
					if i == 1 {
						anchor = dig
					}
				}
			}
			r.records[bestPos] = record{sig: sig, sid: rec.sid, dig: dig}
			// 会话从“只有 1 条”长到“有完整前缀”时补记一次：1 条消息就是
			// system prompt，几乎人人相同，不能当身份。
			if len(rec.sig) < 2 && persist {
				r.spoolSave(rec.sid, len(sig), dig, anchor)
			}
		}
		moved := r.records[bestPos]
		r.records = append(r.records[:bestPos], r.records[bestPos+1:]...)
		r.records = append(r.records, moved)
		r.reindex()
		r.reused++
		return rec.sid, bestK
	}

	// 内存里没有：先看持久化里有没有“这段前缀的旧主人”。走到这里的典型场景
	// 是刚重启（内存表空），但它对“前缀中段被改写”同样有效。
	sid, mlen, anchor := "", 0, ""
	dig := ""
	for i, item := range sig {
		dig = ChainStep(dig, item)
		if i == 1 {
			anchor = dig
		}
		// i>=1：至少两条消息才算证据，单独一条 system prompt 说明不了是谁。
		if i >= 1 {
			if got, ok := r.durable[dig]; ok {
				sid, mlen = got.sid, i+1
			}
		}
	}
	if sid == "" {
		sid = "ses_" + SHA(strings.Join(sig, "|"), 32)
		r.newSessions++
		mlen = 0
	} else {
		r.recovered++
	}
	r.records = append(r.records, record{sig: sig, sid: sid, dig: dig})
	for len(r.records) > r.max {
		r.records = r.records[1:]
	}
	r.reindex()
	if persist {
		r.spoolSave(sid, len(sig), dig, anchor)
	}
	return sid, mlen
}

func equalPrefix(a, b []string, n int) bool {
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// spoolSave 把“这段前缀属于这个会话”记下来。必须在持有 r.mu 时调用。
//
// anchor 是长度为 2 时的摘要（H(2)）：与长度无关的身份锚点。有了它，
// “会话退回到某个更早的点”之后即使重启也能接回同一个命名空间 —— 否则库里
// 只有最长那个前缀，短的那一版永远匹配不上。代价是每条会话多一行。
func (r *Registry) spoolSave(sid string, n int, dig, anchor string) {
	if n < 2 {
		return
	}
	marks := [][2]any{{n, dig}}
	if anchor != "" && anchor != dig {
		marks = append(marks, [2]any{2, anchor})
	}
	for _, mk := range marks {
		k := mk[0].(int)
		d := mk[1].(string)
		r.durable[d] = durableMark{sid: sid, n: k}
		if len(r.durable) > 8192 {
			for key := range r.durable {
				delete(r.durable, key)
				break
			}
		}
		if r.spool != nil {
			r.spool.SaveSessionPrefix(sid, k, d)
		}
	}
}

func (r *Registry) chain(sig []string, upto int) string {
	n := len(sig)
	if upto >= 0 && upto < n {
		n = upto
	}
	dig := ""
	for i := 0; i < n; i++ {
		dig = ChainStep(dig, sig[i])
	}
	return dig
}

// convMatch 用库里的摘要验证“这段历史还是上一轮那段吗”。
//
// 返回 (匹配条数, 库里基线是否已失效)。第二个值决定要不要立刻重建基线：
// 前缀真被改写了就必须马上换掉旧摘要，否则下一次重启还会拿它误判。
func (r *Registry) convMatch(sid string, sig []string) (int, bool) {
	r.mu.Lock()
	st, ok := r.convDurable[sid]
	r.mu.Unlock()
	if !ok {
		return 0, false
	}
	// st.n > len(sig)：本轮历史比上次记录的短（会话回退过），那条摘要对应
	// 更长的历史，在这里验证不了 —— 报 0 并重建基线。
	if st.n < 2 || st.n > len(sig) {
		return 0, true
	}
	if r.chain(sig, st.n) == st.dig {
		return st.n, false
	}
	return 0, true
}

// convTouch 维护 sid -> 最新历史摘要。
func (r *Registry) convTouch(sid string, sig []string, stale bool) {
	n := len(sig)
	if n < 2 {
		return
	}
	r.mu.Lock()
	st, ok := r.convDurable[sid]
	var need bool
	if ok && !stale {
		// 没变，或者只涨了几条（还没攒到 ConvSaveStep）—— 不重算。
		// 变短（会话回退）必须重算：旧摘要对应的是更长的那版历史。
		if n == st.n || (n > st.n && n-st.n < ConvSaveStep) {
			r.mu.Unlock()
			return
		}
	}
	need = true
	r.mu.Unlock()
	if !need {
		return
	}
	dig := r.chain(sig, -1)
	r.mu.Lock()
	r.convDurable[sid] = convMark{n: n, dig: dig}
	// 内存副本也要有界。
	for len(r.convDurable) > 8192 {
		for key := range r.convDurable {
			delete(r.convDurable, key)
			break
		}
	}
	r.mu.Unlock()
	if r.spool != nil {
		r.spool.SaveConvPrefix(sid, n, dig)
	}
}

// reindex 重建 首消息 -> 位置列表。记录数 <= max，重建成本可忽略。
func (r *Registry) reindex() {
	b := make(map[string][]int, len(r.records))
	for i, rec := range r.records {
		if len(rec.sig) > 0 {
			b[rec.sig[0]] = append(b[rec.sig[0]], i)
		}
	}
	r.buckets = b
}

// Size 是内存里记录的会话数。
func (r *Registry) Size() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.records)
}

// Stats 给 /health 与 /api/summary 用。
func (r *Registry) Stats() map[string]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return map[string]int{
		"sessions":     len(r.records),
		"new_sessions": r.newSessions,
		"reused":       r.reused,
		"recovered":    r.recovered,
	}
}
