// Package cachediag 回答一个问题：这一轮为什么没命中缓存。
//
// 目的不是再记一个命中率数字，而是给出归因：把本轮消息逐条与“共享最长前缀
// 的历史轮次”比对，找出第一次分叉的位置。那个位置之前的部分还能命中，之后
// 全部作废 —— 这就是要报给用户的结论。
package cachediag

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Jayvinz/simple-llm-router/internal/session"
	"github.com/Jayvinz/simple-llm-router/internal/usage"
)

// PrevRecord 是库里上一轮的记录（给“丢基线后回查”用）。
type PrevRecord struct {
	TS     float64
	Prompt int
	Cached int
	Agent  string
}

// Result 是一次诊断的完整结果。字段名与历史 JSON 输出保持一致。
type Result struct {
	SID       string `json:"sid"`
	Model     string `json:"model"`
	Msgs      int    `json:"msgs"`
	PrevMsgs  *int   `json:"prev_msgs"`
	FirstTurn bool   `json:"first_turn"`
	// SameConversation 表示找到了可信的上一轮基准；false 就是首轮。
	SameConversation bool     `json:"same_conversation"`
	BaseSID          *string  `json:"base_sid"`
	SIDChanged       bool     `json:"sid_changed"`
	Compressed       bool     `json:"compressed"`
	Truncated        bool     `json:"truncated"`
	DivergeAt        *int     `json:"diverge_at"`
	DivergeReason    string   `json:"diverge_reason"`
	DivergeText      string   `json:"diverge_text"`
	ModelSwitched    bool     `json:"model_switched"`
	Kept             int      `json:"kept"`
	PrevFromDB       bool     `json:"prev_from_db,omitempty"`
	DBPrevCached     int      `json:"db_prev_cached,omitempty"`
	IdleMin          *float64 `json:"idle_min,omitempty"`
	IdleGap          *float64 `json:"idle_gap,omitempty"`
	Idle             bool     `json:"idle,omitempty"`
	PrevCached       *int     `json:"prev_cached"`
	Prompt           int      `json:"prompt"`
	Cached           int      `json:"cached"`
	Hit              float64  `json:"hit"`
	TTFTms           *float64 `json:"ttft_ms"`
	DurMs            float64  `json:"dur_ms"`
	Verdict          string   `json:"verdict"`
}

type meta struct {
	model  string
	ts     float64
	cached *int
}

// Diag 是缓存命中诊断器。
type Diag struct {
	mu       sync.Mutex
	last     map[string][]string
	lastMeta map[string]meta
	order    []string

	Events    []*Result
	maxEvents int

	raw *session.Registry

	// prevLookup 回查库内上一轮（sid -> 记录）。没有它的话，进程重启/基线
	// 淘汰之后的第一条请求只能报“首轮”，而它往往明明是第 485 轮，真实原因
	// 是空闲太久上游缓存过期。
	prevLookup func(sid string) *PrevRecord
}

// 判定“同一段对话”的门槛。
//
// 为什么不能只看公共前缀长度：第 0 条永远是同一段 system prompt
// （"This conversation is powered by ..."），所以任意两个请求的前缀至少有
// 1 条相同。只凭 k >= 1 就认定“这是同一段对话的后续”，会把一个全新会话认成
// 某个无关会话的延续 —— 首轮的 miss 于是被报成“前缀被破坏”。实测 8 条
// MISS! 告警里 4 条都是这个原因。
//
// 为什么也不能只看比例：新会话首轮往往只有 2 条消息，“重合 1 条 / 共 2 条”
// = 50%，任何比例门槛在分母这么小时都会放行。
//
// 所以两个条件必须同时成立：
//
//	重合条数 >= MinSharedMsgs  (排除“只有 system prompt 相同”)
//	重合占比 >= 2/3            (排除“只撞上零散几条”)
const MinSharedMsgs = 3

// IdleMinMinutes：空闲多少分钟之后，“前缀完整但命中骤降”可以归因为上游
// prompt cache 过期。12-12 全天 5078 条明细的实测接缝：<=32 分钟续轮仍有
// 95%+，45 分钟掉到 0.7%，82 分钟 0%。取 30 作为保守下界：比它短的空隙不该
// 拿 TTL 当解释，那是真的缓存被破坏。
const IdleMinMinutes = 30.0

// New 造一个诊断器。
func New() *Diag {
	return &Diag{
		last:      map[string][]string{},
		lastMeta:  map[string]meta{},
		maxEvents: 500,
		raw:       session.NewRegistry(session.ModePrefix, 8, false, nil),
	}
}

// AttachPrevLookup 注入“查库内上一轮”的回调。只读，不参与定键。
func (c *Diag) AttachPrevLookup(fn func(sid string) *PrevRecord) { c.prevLookup = fn }

// RawSig 是原始字节指纹（不做时间归一化）。
//
// 为什么诊断不能用会话指纹：会话指纹为了“跨轮稳定”会把“当前时间 19:40:11”
// 这类易变文本归一成同一个值 —— 而上游缓存是按**原始字节**做前缀匹配的。
// 于是上游明明 miss 了，诊断却认为前缀没变，查不出原因。
func (c *Diag) RawSig(msgs []any) []string {
	c.mu.Lock()
	raw := c.raw
	c.mu.Unlock()
	return raw.BuildSig(msgs)
}

func preview(m map[string]any, n int) string {
	var text string
	switch c := m["content"].(type) {
	case string:
		text = c
	case []any:
		var b strings.Builder
		for _, part := range c {
			if p, ok := part.(map[string]any); ok {
				if s, ok := p["text"].(string); ok {
					b.WriteString(s)
				}
			}
		}
		text = b.String()
	}
	text = strings.TrimSpace(strings.ReplaceAll(text, "\n", " "))
	if len(text) > n {
		return text[:n] + "…"
	}
	return text
}

func prefixLen(a, b []string) int {
	k := 0
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for k < n && a[k] == b[k] {
		k++
	}
	return k
}

func sharedCount(a, b []string) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	count := 0
	for i := 0; i < n; i++ {
		if a[i] == b[i] {
			count++
		}
	}
	return count
}

// Compare 找出与本次请求共享最长前缀的历史轮次，与它比对。
//
// 为什么不能只看同 sid 的上一轮：会话 ID 是靠前缀链算出来的，前缀一旦被
// 改写（比如 system prompt 里加了时间戳），sid 就变了，于是“同 sid 的上一轮”
// 根本不存在，诊断会误判成“首轮”而静默放过 —— 恰恰是最该报警的那种情况。
//
// 上游缓存的本质是“最长公共前缀”。所以诊断也必须这么找。
func (c *Diag) Compare(sid string, sig []string, msgs []any, model string) *Result {
	c.mu.Lock()
	defer c.mu.Unlock()

	// 统一用“这段对话还能复用多少”来判断候选是否可信。
	// 前缀长度 k 与整体重合度 ov 是两件事：第 1 条被改写时 k 会掉到 1，但
	// 其余 160 条仍完全一致 —— 那种情况恰恰最该报警，不能因为 k 小就把候选
	// 整个丢掉。
	trust := func(shared, total int) bool {
		if shared < MinSharedMsgs {
			return false
		}
		return shared*3 >= total*2
	}

	var cand []string
	if prev, ok := c.last[sid]; ok && len(prev) > 0 {
		cand = append(cand, sid)
	}

	// 兜底一：最长公共前缀。要求前缀够长才算数，否则“只有 system prompt
	// 相同”会被当成同一段对话。
	bestOther, bestK := "", 0
	for _, k2 := range c.order {
		if k2 == sid {
			continue
		}
		s2 := c.last[k2]
		if len(s2) == 0 {
			continue
		}
		if k := prefixLen(s2, sig); k > bestK {
			bestK, bestOther = k, k2
		}
	}
	if bestOther != "" && bestK >= MinSharedMsgs {
		cand = append(cand, bestOther)
	}

	// 兜底二：第 0 条被改写导致公共前缀为 0 时，前缀长度判断完全失效
	// （最坏情况：system prompt 里插了时间戳，整条前缀作废，恰恰最该报警）。
	// 这时改用“整体重合度”：同一段对话被改了开头，其余消息仍会大量重合；
	// 真正的新对话则只有 system prompt 重合。
	if len(cand) == 0 {
		bestOv, bestOvKey, bestLen := 0, "", 0
		for _, k2 := range c.order {
			s2 := c.last[k2]
			if len(s2) == 0 {
				continue
			}
			if ov := sharedCount(s2, sig); ov > bestOv {
				bestOv, bestOvKey = ov, k2
				bestLen = len(s2)
				if len(sig) < bestLen {
					bestLen = len(sig)
				}
			}
		}
		if bestOvKey != "" && trust(bestOv, bestLen) {
			cand = append(cand, bestOvKey)
		}
	}

	// 选公共前缀最长的那个候选；前缀打平时取整体重合度更高的，否则会因为
	// 遍历顺序挑中一个关系更远的会话，prev_cached 跟着串号。
	chosen := ""
	chosenK, chosenOv := -1, -1
	for _, csid := range cand {
		csig := c.last[csid]
		k := prefixLen(csig, sig)
		ov := sharedCount(csig, sig)
		if k > chosenK || (k == chosenK && ov > chosenOv) {
			chosen, chosenK, chosenOv = csid, k, ov
		}
	}
	var prevSig []string
	prevMeta := meta{}
	baseSID := ""
	if chosen != "" {
		prevSig = c.last[chosen]
		prevMeta = c.lastMeta[chosen]
		baseSID = chosen
	}
	sameConv := prevSig != nil

	// 内存里没有基线（刚重启，或该会话的基线被淘汰），但库里还有它上一轮的
	// 记录。不查的话只能报“首轮”，结论对不上，0 条匹配也跟着失去意义。
	var prevDB *PrevRecord
	if !sameConv && c.prevLookup != nil {
		prevDB = c.prevLookup(sid)
	}

	r := &Result{
		SID: sid, Model: model, Msgs: len(sig),
		FirstTurn: !sameConv, SameConversation: sameConv,
		ModelSwitched: prevMeta.model != "" && prevMeta.model != model,
	}
	if baseSID != "" {
		b := baseSID
		r.BaseSID = &b
		r.SIDChanged = baseSID != sid
	}
	if prevSig != nil {
		n := len(prevSig)
		r.PrevMsgs = &n
	}
	if prevDB != nil {
		// 这个会话在库里有过记录 —— 不管内存记不记得，它都不是首轮。
		// 顺手把“空了多久”算出来，那是判断上游缓存是否过期的唯一依据。
		r.FirstTurn = false
		r.PrevFromDB = true
		r.DBPrevCached = prevDB.Cached
		idle := (float64(time.Now().UnixNano())/1e9 - prevDB.TS) / 60.0
		if idle < 0 {
			idle = 0
		}
		r.IdleMin = &idle
	} else if prevMeta.ts > 0 {
		// 内存基线还在，也照样能算间隔 —— 但写进 idle_gap 而不是 idle_min：
		// 后者是要落库、要上面板的一列，每轮都填会让每一行都挂一个“闲 0m”。
		// 只有真判成空闲过期时，才把它提升成 idle_min。
		gap := (float64(time.Now().UnixNano())/1e9 - prevMeta.ts) / 60.0
		if gap < 0 {
			gap = 0
		}
		r.IdleGap = &gap
	}
	if prevSig != nil {
		r.Kept = chosenK
		// 只有同一段对话才谈得上“分叉”。新会话与本轮的长度差不代表任何前缀
		// 关系，报分叉位置只会制造噪音。
		minLen := len(prevSig)
		if len(sig) < minLen {
			minLen = len(sig)
		}
		switch {
		case chosenK == 0 && minLen > 0:
			// 公共前缀 0：首条就被改写，上游一个 token 都复用不到
			at := 0
			r.DivergeAt = &at
			if len(msgs) > 0 {
				if m, ok := msgs[0].(map[string]any); ok {
					r.DivergeText = fmt.Sprintf("role=%v %q", m["role"], preview(m, 40))
					r.Compressed = session.IsCompactMsg(m)
				}
			}
			r.DivergeReason = "首条即分叉 (最坏: 整条前缀作废)"
		case chosenK < minLen:
			at := chosenK
			r.DivergeAt = &at
			if chosenK < len(msgs) {
				if cur, ok := msgs[chosenK].(map[string]any); ok {
					r.DivergeText = fmt.Sprintf("role=%v %q", cur["role"], preview(cur, 40))
					r.DivergeReason = "该条消息内容与上轮不同"
					if chosenK == 0 {
						r.DivergeReason = "首条即分叉 (最坏: 整条前缀作废)"
					}
					// 分叉点是压缩摘要 -> 客户端原地压缩，不是缓存被破坏。
					r.Compressed = session.IsCompactMsg(cur)
				}
			}
		default:
			if len(sig) > len(prevSig) {
				r.DivergeReason = fmt.Sprintf("正常追加 %d 条", len(sig)-len(prevSig))
			} else if len(sig) < len(prevSig) {
				// 走到这里说明 k == min(...) == len(sig)：本轮的历史是上轮的
				// **完整前缀**，只是变短了。这是回退/重开，不是缓存被破坏。
				r.Truncated = true
				r.DivergeReason = fmt.Sprintf("消息变少 %d 条 (会话回退/历史被截断)",
					len(prevSig)-len(sig))
			}
		}
	}

	// 更新基线。必须把上一轮的 cached 带过来：Record 要靠它判断“cached 是
	// 从有到无，还是一直没有”，如果这里整个覆盖掉，prev_c 恒为 nil，
	// “缓存从有到无”和“cached 下降”两个分支永远不会触发。
	c.last[sid] = sig
	c.lastMeta[sid] = meta{model: model, ts: float64(time.Now().UnixNano()) / 1e9,
		cached: prevMeta.cached}
	c.trackLocked(sid)
	if len(c.last) > 512 {
		c.evictLocked(128)
	}
	return r
}

func (c *Diag) trackLocked(sid string) {
	for _, s := range c.order {
		if s == sid {
			return
		}
	}
	c.order = append(c.order, sid)
}

func (c *Diag) evictLocked(n int) {
	type pair struct {
		sid string
		ts  float64
	}
	all := make([]pair, 0, len(c.order))
	for _, sid := range c.order {
		all = append(all, pair{sid, c.lastMeta[sid].ts})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].ts < all[j].ts })
	for i := 0; i < n && i < len(all); i++ {
		sid := all[i].sid
		delete(c.last, sid)
		delete(c.lastMeta, sid)
	}
	kept := c.order[:0]
	for _, sid := range c.order {
		if _, ok := c.last[sid]; ok {
			kept = append(kept, sid)
		}
	}
	c.order = kept
}

// Record 拿到上游 usage 后补全诊断并给出结论。
func (c *Diag) Record(r *Result, u usage.Usage, ttft *float64, durMs float64) *Result {
	if r == nil {
		return nil
	}
	p := u.PromptTokens
	cd := u.CachedTokens
	r.Prompt, r.Cached = p, cd
	r.Hit = 0
	if p != 0 {
		r.Hit = float64(cd) / float64(p)
	}
	r.TTFTms = ttft
	r.DurMs = durMs

	// 上一轮的 cached 必须在锁内取：Compare 已经写入本轮基线，而并发的另一轮
	// 可能正好在这两步之间覆盖它。
	//
	// 但只有在确认“base_sid 是本轮同一段对话”时才允许回退。否则一个全新会话
	// 会继承无关会话的 cached，报出“cached 下降 (107264->13056)”这种假跌幅 ——
	// 数字看起来很具体，反而比不报更误导人。
	c.mu.Lock()
	var prevC *int
	if m, ok := c.lastMeta[r.SID]; ok {
		prevC = m.cached
	}
	if prevC == nil && r.BaseSID != nil && r.SameConversation {
		if m, ok := c.lastMeta[*r.BaseSID]; ok {
			prevC = m.cached
		}
	}
	c.mu.Unlock()
	// 内存里没有（重启/淘汰），但库里查到了上一条 —— 用它，别浪费。
	if prevC == nil && r.PrevFromDB {
		v := r.DBPrevCached
		prevC = &v
	}
	r.PrevCached = prevC

	// 结论。顺序很重要：先排除“物理上不可能命中”的情形，剩下的 cached==0
	// 才是真的异常。
	//
	// 注意 prevC 为 nil 时绝不能报“破坏”/“下降”：没有可比的上轮，就无从
	// 判断缓存是否变少了。这类请求只能是“首轮”或“持续 miss”。
	switch {
	case r.FirstTurn:
		r.Verdict = "首轮 (无可复用前缀, miss 正常)"
	case r.Truncated:
		// 会话回退 / 上下文被压缩后重开：本轮历史是上轮的完整前缀，只是变短。
		// cached 必然比上一轮小（prompt 本身就小了），这不是缓存失效。
		r.Verdict = fmt.Sprintf("会话回退 (历史 %d->%d 条): 前缀完整, cached 变小属正常",
			derefInt(r.PrevMsgs), r.Msgs)
	case r.Compressed:
		// 客户端原地压缩：历史被一条摘要替换，但会话 id 没变，于是同一个缓存
		// 命名空间里的前缀被改写。压缩点之前的部分一般仍然命中。
		if cd > 0 {
			r.Verdict = fmt.Sprintf("客户端原地压缩 (历史被摘要替换): 命中 %d token 是压缩点之前的部分, 其余重算", cd)
		} else {
			r.Verdict = "客户端原地压缩 (历史被摘要替换): 压缩点之前也未能命中, 整段重算"
		}
	case p <= 1024 && cd == 0:
		r.Verdict = "prompt 过短, 未达缓存块粒度 (预期 miss)"
	case prevC != nil && *prevC >= 1024 && cd < int(float64(*prevC)*0.9) &&
		r.DivergeAt == nil && r.IdleGap != nil && *r.IdleGap >= IdleMinMinutes:
		// 基线还在、前缀一条都没变、上一轮命中一大截，本轮却几乎清零。
		// 消息链完整就排除了“客户端改写了历史”，唯一剩下的解释是上游把缓存
		// 块丢了 —— 上游 prompt cache 有 TTL，空久了就会过期。
		gap := *r.IdleGap
		r.Idle = true
		v := float64(int(gap*10+0.5)) / 10
		r.IdleMin = &v
		r.Verdict = fmt.Sprintf("空闲 %.1f 分钟后上游缓存过期 (上轮命中 %d, 本轮 %d; 前缀未变)",
			gap, *prevC, cd)
	case r.PrevFromDB && prevC != nil && *prevC >= 1024 &&
		cd < int(float64(*prevC)*0.9) && derefFloat(r.IdleMin) >= IdleMinMinutes:
		// 内存基线丢了，库里上一轮还命中一大截，本轮却几乎清零。上游 prompt
		// cache 有 TTL：12-12 实测 32 分钟内续轮仍 95%+，45 分钟就掉到 0.7%,
		// 82 分钟 0% —— 这是物理规律，不是前缀被改写。
		//
		// 门槛和上面那条一致：库里查到的空隙如果只有几分钟，TTL 解释不了，
		// 那就是真的前缀被改写了 —— 让它落到下面的"破坏"分支去报警，而不是
		// 用一句"缓存过期"把真故障糊过去。
		r.Idle = true
		r.Verdict = fmt.Sprintf("空闲 %.1f 分钟后上游缓存过期 (上轮命中 %d, 本轮 %d)",
			derefFloat(r.IdleMin), *prevC, cd)
	case r.PrevFromDB && prevC != nil && cd*10 >= *prevC*9:
		// 同样丢了基线，但缓存还在 —— 这时候不该报警，也不该说“首轮”。
		// 必须真的"未降"才走这里：上面那条带 TTL 门槛的下降分支被门槛挡下来
		// 时，命中是**降了**的，不能让这条把它接走 —— 否则真故障会被一句
		// "前缀仍被复用"糊过去。
		r.Verdict = fmt.Sprintf("基线丢失但命中未降 (空闲 %.1f 分钟): 前缀仍被复用",
			derefFloat(r.IdleMin))
	case cd == 0 && prevC == nil:
		r.Verdict = "持续 miss (无可比上轮)"
	case cd == 0 && prevC != nil && *prevC > 0:
		r.Verdict = "缓存从有到无 -> 前缀被破坏"
	case cd == 0 && r.DivergeAt != nil:
		r.Verdict = "前缀被改写, 且本轮未能命中任何缓存块"
	case cd == 0:
		r.Verdict = "持续 miss"
	case prevC != nil && cd < *prevC:
		r.Verdict = fmt.Sprintf("cached 下降 (%d->%d) -> 前缀部分失效", *prevC, cd)
	case r.DivergeAt != nil && cd > 0:
		// 前缀被改了，但改的位置在命中范围之后 -> 仍有部分命中
		r.Verdict = fmt.Sprintf("前缀在第 %d 条被改写, 但前 %d token 仍命中", *r.DivergeAt, cd)
	case prevC != nil && cd > *prevC:
		r.Verdict = "cached 增长 -> 前缀正常复用"
	case strings.HasPrefix(r.DivergeReason, "正常追加"):
		r.Verdict = "cached 持平 (追问太短, 未跨过下一缓存块)"
	default:
		r.Verdict = "cached 持平 (对话未变长)"
	}

	// 更新基线的 cached
	c.mu.Lock()
	if m, ok := c.lastMeta[r.SID]; ok {
		v := cd
		m.cached = &v
		c.lastMeta[r.SID] = m
	}
	c.Events = append(c.Events, r)
	if len(c.Events) > c.maxEvents {
		c.Events = c.Events[len(c.Events)-c.maxEvents:]
	}
	c.mu.Unlock()
	return r
}

func derefInt(v *int) int {
	if v == nil {
		return 0
	}
	return *v
}

func derefFloat(v *float64) float64 {
	if v == nil {
		return 0
	}
	return *v
}

// Recent 返回最近 n 条事件（给 /api/cache-report）。
func (c *Diag) Recent(n int) []*Result {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n > len(c.Events) {
		n = len(c.Events)
	}
	out := make([]*Result, n)
	copy(out, c.Events[len(c.Events)-n:])
	return out
}

// Report 汇总：全局 + 按结论分类 + 最坏会话。
func (c *Diag) Report() map[string]any {
	c.mu.Lock()
	ev := make([]*Result, len(c.Events))
	copy(ev, c.Events)
	c.mu.Unlock()

	if len(ev) == 0 {
		return map[string]any{"total": 0}
	}
	totP, totC := 0, 0
	verdicts := map[string]int{}
	type sessStat struct {
		turns      int
		prompt     int
		cached     int
		missStreak int
		worst      string
	}
	per := map[string]*sessStat{}
	for _, e := range ev {
		totP += e.Prompt
		totC += e.Cached
		verdicts[e.Verdict]++
		s := per[e.SID]
		if s == nil {
			s = &sessStat{}
			per[e.SID] = s
		}
		s.turns++
		s.prompt += e.Prompt
		s.cached += e.Cached
		if e.Cached == 0 && e.Prompt > 1024 {
			s.missStreak++
		}
		if strings.Contains(e.Verdict, "破坏") {
			s.worst = e.DivergeText
			if s.worst == "" {
				s.worst = e.Verdict
			}
		}
	}
	var worst []map[string]any
	for sid, s := range per {
		if s.missStreak >= 2 {
			worst = append(worst, map[string]any{
				"sid": sid, "turns": s.turns, "prompt": s.prompt,
				"cached": s.cached, "miss_streak": s.missStreak, "worst": s.worst,
			})
		}
	}
	sort.Slice(worst, func(i, j int) bool {
		return worst[i]["miss_streak"].(int) > worst[j]["miss_streak"].(int)
	})
	if len(worst) > 10 {
		worst = worst[:10]
	}
	hit := 0.0
	if totP > 0 {
		hit = float64(totC) / float64(totP)
	}
	return map[string]any{
		"total":          len(ev),
		"prompt_tokens":  totP,
		"cached_tokens":  totC,
		"hit_rate":       hit,
		"verdicts":       verdicts,
		"sessions":       len(per),
		"worst_sessions": worst,
	}
}
