package keypool

import (
	"crypto/sha256"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSplitSpecs(t *testing.T) {
	got, _ := SplitSpecsWarn("main=oc_sk_aaaa, backup=oc_sk_bbbb\nspare=oc_sk_cccc")
	if len(got) != 3 {
		t.Fatalf("应拆出 3 个, 实际 %d: %+v", len(got), got)
	}
	if got[0].Label != "main" || got[0].Key != "oc_sk_aaaa" {
		t.Fatalf("label=key 解析错误: %+v", got[0])
	}
	if got[2].Label != "spare" || got[2].Key != "oc_sk_cccc" {
		t.Fatalf("换行分隔解析错误: %+v", got[2])
	}

	// 带 padding 的 key：oc_sk_abc== 不能按第一个 = 切成 label=oc_sk_abc / key==
	single, _ := SplitSpecsWarn("oc_sk_abc==")
	if len(single) != 1 || single[0].Key != "oc_sk_abc==" || single[0].Label != "" {
		t.Fatalf("base64 风格 key 被切坏了: %+v", single)
	}
	// label 形式下，后半段里再出现的 = 属于 key
	labeled, _ := SplitSpecsWarn("main=sk-abcdefgh==")
	if len(labeled) != 1 || labeled[0].Label != "main" || labeled[0].Key != "sk-abcdefgh==" {
		t.Fatalf("label 形式下的 padding 被切断: %+v", labeled)
	}
}

func TestBuildDedupesAndFallsBack(t *testing.T) {
	p, warn := Build("a=oc_sk_aaaa1111, b=oc_sk_aaaa1111", "oc_sk_singl7777", "serial")
	if warn != "" {
		t.Fatalf("serial 不该有警告: %s", warn)
	}
	if p.Len() != 1 {
		t.Fatalf("同一个 key 写两遍只算一个, 实际 %d", p.Len())
	}
	p, _ = Build("", "oc_sk_only9999", "serial")
	if p.Len() != 1 {
		t.Fatalf("多 key 为空时应退回单 key: %d", p.Len())
	}
	p, warn = Build("oc_sk_aaaa1111", "", "roundrobin")
	if p.Mode() != ModeSerial {
		t.Fatalf("非法模式应回落 serial: %q", p.Mode())
	}
	if warn == "" {
		t.Fatal("非法模式应留下警告（否则用户以为在用负载均衡）")
	}
}

func TestSerialOrder(t *testing.T) {
	p, _ := Build("a=oc_sk_aaaa1111, b=oc_sk_bbbb2222", "", "serial")
	for i := 0; i < 5; i++ {
		e := p.Pick("", nil)
		if e == nil || e.Label != "a" {
			t.Fatalf("serial 应永远先用第一个: %+v", e)
		}
	}
	// 第一个不可用时才轮到第二个
	first := p.ByKid(Kid("oc_sk_aaaa1111"))
	p.Report(first, 402, "insufficient balance")
	e := p.Pick("", nil)
	if e == nil || e.Label != "b" {
		t.Fatalf("第一个 key 额度耗尽后应换第二个: %+v", e)
	}
}

func TestBalanceStickyAndMinimalDisruption(t *testing.T) {
	p, _ := Build("a=oc_sk_aaaa1111, b=oc_sk_bbbb2222, c=oc_sk_cccc3333", "", "balance")
	// 同一会话必须固定同一个 key —— 中途换 key 等于换一份前缀缓存，
	// 命中率会从 95% 掉到 0。
	picks := map[string]string{}
	for i := 0; i < 50; i++ {
		sid := "ses_" + string(rune('A'+i%7))
		e := p.Pick(sid, nil)
		if prev, ok := picks[sid]; ok && prev != e.Kid {
			t.Fatalf("会话 %s 的 key 漂移了: %s -> %s", sid, prev, e.Kid)
		}
		picks[sid] = e.Kid
	}
	// 少一个 key 时，只有原本落在它身上的会话迁移
	before := map[string]string{}
	for i := 0; i < 100; i++ {
		sid := "s" + strings.Repeat("x", i%5) + string(rune('a'+i%26))
		before[sid] = p.Pick(sid, nil).Kid
	}
	dropped := Kid("oc_sk_bbbb2222")
	exclude := map[string]bool{dropped: true}
	moved, total := 0, 0
	for sid, old := range before {
		total++
		if old == dropped {
			moved++
			continue
		}
		if got := p.Pick(sid, exclude).Kid; got != old {
			t.Fatalf("会话 %s 落到了别的 key 上 (%s -> %s)；rendezvous 应尽量少迁移", sid, old, got)
		}
	}
	if moved == 0 {
		t.Log("提示: 该样本里没有会话落在被移除的 key 上，断言没覆盖迁移分支")
	}
}

func TestReportStateMachine(t *testing.T) {
	p, _ := Build("a=oc_sk_aaaa1111", "", "serial")
	e := p.ByKid(Kid("oc_sk_aaaa1111"))

	// 5xx / 网络错误不动 key 状态 —— 上游抖一下不能把所有号判死。
	if st := p.Report(e, 500, "boom"); st != "" {
		t.Fatalf("500 不该改 key 状态, 得到 %q", st)
	}
	if e.State != StateActive {
		t.Fatalf("500 后状态应仍是 active: %q", e.State)
	}

	if st := p.Report(e, 429, "rate limited"); st != StateCooling {
		t.Fatalf("429 应进 cooling, 得到 %q", st)
	}
	if e.Available() {
		t.Fatal("cooling 期间不该可用")
	}

	// 402 是额度问题 -> 长冷却
	e.State, e.Until, e.Fails = StateActive, 0, 0
	if st := p.Report(e, 402, "payment required"); st != StateExhausted {
		t.Fatalf("402 应进 exhausted, 得到 %q", st)
	}

	// 带额度字样的 429 也算额度问题
	e.State, e.Until, e.Fails = StateActive, 0, 0
	if st := p.Report(e, 429, "insufficient quota"); st != StateExhausted {
		t.Fatalf("带额度字样的 429 应进 exhausted, 得到 %q", st)
	}

	// 401 -> invalid
	e.State, e.Until, e.Fails = StateActive, 0, 0
	if st := p.Report(e, 401, "bad key"); st != StateInvalid {
		t.Fatalf("401 应进 invalid, 得到 %q", st)
	}

	// 成功即恢复
	if st := p.Report(e, 200, ""); st != StateActive {
		t.Fatalf("2xx 应恢复 active, 得到 %q", st)
	}
	if e.Fails != 0 || e.LastError != "" {
		t.Fatalf("恢复时应清掉失败计数与错误: %+v", e)
	}
}

func TestDisabledKeyNotRevivedByReport(t *testing.T) {
	p, _ := Build("a=oc_sk_aaaa1111", "", "serial")
	e := p.ByKid(Kid("oc_sk_aaaa1111"))
	if _, err := p.SetState(e.Kid, "disable"); err != nil {
		t.Fatal(err)
	}
	if st := p.Report(e, 200, ""); st != StateDisabled || e.State != StateDisabled {
		t.Fatalf("停用的 key 不该被在飞请求的成功回报复活: st=%q state=%q", st, e.State)
	}
	if st := p.Report(e, 401, "bad key"); st != StateDisabled || e.State != StateDisabled {
		t.Fatalf("停用的 key 失败回报也不该改状态: st=%q state=%q", st, e.State)
	}
	if p.Pick("", nil) != nil {
		t.Fatal("停用的 key 不该再被选中")
	}
}

func TestBackoffGrowsAndCaps(t *testing.T) {
	if Backoff(20, 600, 1) != 20 {
		t.Fatal("第一次冷却应等于基数")
	}
	if Backoff(20, 600, 2) != 40 {
		t.Fatal("第二次应翻倍")
	}
	if Backoff(20, 600, 100) != 600 {
		t.Fatal("应封顶在 max")
	}
	// 指数本身封顶在 16：不封顶的话 2^(fails-1) 对 1<<20 次失败是个天文数字，
	// 乘 float 会溢出成 +Inf 或离谱的值。封顶后 1*2^16 = 65536，稳定可预期。
	if got := Backoff(1, 1e18, 1<<20); got != 65536 {
		t.Fatalf("超大 fails 应被指数上限夹住(65536), 得到 %v", got)
	}
}

func TestExhaustedMessageExplainsEachKey(t *testing.T) {
	p, _ := Build("a=oc_sk_aaaa1111, b=oc_sk_bbbb2222", "", "serial")
	p.Report(p.ByKid(Kid("oc_sk_aaaa1111")), 402, "no credit")
	p.SetState(Kid("oc_sk_bbbb2222"), "disable")
	msg := p.ExhaustedMessage()
	for _, want := range []string{"a(额度耗尽", "b(已停用"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("提示里缺少 %q: %s", want, msg)
		}
	}
}

func TestStatePersistenceRoundTrip(t *testing.T) {
	p, _ := Build("a=oc_sk_aaaa1111, b=oc_sk_bbbb2222", "", "serial")
	p.Report(p.ByKid(Kid("oc_sk_aaaa1111")), 401, "invalid")
	p.SetState(Kid("oc_sk_bbbb2222"), "disable")

	// 重启：同样的配置，状态从库里恢复
	p2, _ := Build("a=oc_sk_aaaa1111, b=oc_sk_bbbb2222", "", "serial")
	if n := p2.LoadState(p.Dump()); n != 2 {
		t.Fatalf("应恢复 2 个 key 的状态, 实际 %d", n)
	}
	if p2.ByKid(Kid("oc_sk_aaaa1111")).State != StateInvalid {
		t.Fatal("无效状态没恢复 —— 重启会把坏 key 再撞一遍 401")
	}
	if p2.ByKid(Kid("oc_sk_bbbb2222")).State != StateDisabled {
		t.Fatal("手动停用状态没恢复")
	}
}

func TestSetStateRejectsUnknown(t *testing.T) {
	p, _ := Build("a=oc_sk_aaaa1111", "", "serial")
	if e, err := p.SetState("nope", "disable"); e != nil || err != nil {
		t.Fatalf("未知 kid 应返回 (nil,nil): %v %v", e, err)
	}
	if _, err := p.SetState(Kid("oc_sk_aaaa1111"), "explode"); err == nil {
		t.Fatal("未知动作应报错")
	}
}

func TestOnChangeReceivesSnapshotWithoutDeadlock(t *testing.T) {
	p, _ := Build("a=oc_sk_aaaa1111", "", "serial")
	var got []DumpState
	p.SetOnChange(func(rows []DumpState) { got = rows })
	p.Report(p.ByKid(Kid("oc_sk_aaaa1111")), 429, "slow down")
	if len(got) != 1 || got[0].State != StateCooling {
		t.Fatalf("回调应拿到锁内算好的快照: %+v", got)
	}
	// 回调拿到的是锁内算好的快照，所以调用方**不需要**（也不应该）在回调里
	// 再调 Snapshot()：那会用同一把 Mutex 自锁。Python 版靠 RLock 容忍了这种
	// 重入，Go 的 Mutex 不容忍，所以这里验证的是"数据已经递出来了"。
	p.SetOnChange(func(rows []DumpState) {
		if len(rows) != 1 {
			t.Errorf("回调收到的行数 = %d", len(rows))
		}
	})
	p.Report(p.ByKid(Kid("oc_sk_aaaa1111")), 200, "")
	_ = time.Now()
}

func TestCooldownExpiryBecomesProbeable(t *testing.T) {
	p, _ := Build("a=oc_sk_aaaa1111", "", "serial")
	e := p.ByKid(Kid("oc_sk_aaaa1111"))
	e.State, e.Until, e.Fails = StateCooling, 1, 1 // 早就过期了
	if !e.Available() {
		t.Fatal("冷却到期后应放行一次用来试探")
	}
	if e.StateLabel() != "待验证" {
		t.Fatalf("到期后状态文字应为待验证, 得到 %q", e.StateLabel())
	}
}

func TestMaskedNeverLeaksKey(t *testing.T) {
	p, _ := Build("a=oc_sk_aaaa1111234567890abcdef", "", "serial")
	v := p.Snapshot()[0]
	if strings.Contains(v.Masked, "1234567890abcdef") {
		t.Fatalf("masked 泄露了明文: %q", v.Masked)
	}
	if !strings.HasPrefix(v.Masked, "oc_sk_") || !strings.HasSuffix(v.Masked, "cdef") {
		t.Fatalf("masked 形状不对: %q", v.Masked)
	}
}

func TestSplitSpecsWeights(t *testing.T) {
	specs, warns := SplitSpecsWarn("main=sk-aaaa1111|40, backup=sk-bbbb2222|100%")
	if len(warns) != 0 {
		t.Fatalf("合法权重不该报错: %v", warns)
	}
	if len(specs) != 2 {
		t.Fatalf("应有 2 项, 得到 %d", len(specs))
	}
	if specs[0].Key != "sk-aaaa1111" || specs[0].Weight != 40 {
		t.Fatalf("第一项解析错误: %+v", specs[0])
	}
	if specs[1].Key != "sk-bbbb2222" || specs[1].Weight != 100 {
		t.Fatalf("第二项解析错误(%% 后缀应被吃掉): %+v", specs[1])
	}
	// 不写权重 = 等权（老配置行为不变）
	plain, _ := SplitSpecsWarn("sk-aaaa1111, sk-bbbb2222")
	for _, s := range plain {
		if s.Weight != 0 {
			t.Fatalf("未写权重时应留 0 (由 NewEntry 归一为 1), 得到 %+v", s)
		}
	}
}

func TestSplitSpecsBadWeightWarnsAndDropsSuffix(t *testing.T) {
	specs, warns := SplitSpecsWarn("main=sk-aaaa1111|abc")
	if len(warns) != 1 {
		t.Fatalf("非法权重应报一条告警, 得到 %v", warns)
	}
	if len(specs) != 1 || specs[0].Key != "sk-aaaa1111" {
		t.Fatalf("应保留去掉后缀的 key（否则每次请求都 401）: %+v", specs)
	}
	// 负数 / 超上限不接受；0 是合法的“停用”语法，单独在下面测。
	for _, bad := range []string{"main=sk-aaaa1111|-5", "main=sk-aaaa1111|1001", "main=sk-aaaa1111|Inf"} {
		if _, w := SplitSpecsWarn(bad); len(w) != 1 {
			t.Fatalf("%q 应报错, 得到 %v", bad, w)
		}
	}
	// 告警文案要提 0 的语义，否则用户还是不知道 `|0` 和非法权重的区别。
	_, w := SplitSpecsWarn("main=sk-aaaa1111|abc")
	if len(w) != 1 || !strings.Contains(w[0], "0=停用") {
		t.Fatalf("告警应说明 0=停用, 得到 %v", w)
	}
}

func TestBalanceWeightedShare(t *testing.T) {
	p, warn := Build("a=sk-aaaa1111|40, b=sk-bbbb2222|100", "", "balance")
	if warn != "" {
		t.Fatalf("不该有告警: %s", warn)
	}
	views := p.Snapshot()
	if len(views) != 2 || views[0].Weight != 40 || views[1].Weight != 100 {
		t.Fatalf("权重未带到视图: %+v", views)
	}
	// 期望占比 40/140 = 28.57%，100/140 = 71.43%
	if d := views[0].Share - 40.0/140.0; d > 1e-9 || d < -1e-9 {
		t.Fatalf("期望占比 = %v, want %v", views[0].Share, 40.0/140.0)
	}

	// 实际分流比例: 4000 个会话里 key a 应接近 28.6%
	a, b := views[0], views[1]
	na := 0
	const n = 4000
	for i := 0; i < n; i++ {
		if e := p.Pick("ses_"+strconv.Itoa(i), nil); e != nil && e.Kid == a.Kid {
			na++
		}
	}
	ratio := float64(na) / n
	if ratio < 0.26 || ratio > 0.31 {
		t.Fatalf("权重 40:100 应约有 28.6%% 的会话落在 key a, 实际 %.3f", ratio)
	}
	if na == 0 || na == n {
		t.Fatalf("分流退化成一侧: a=%d/%d (b=%s)", na, n, b.Kid)
	}
}

func TestBalanceStickyAndStableAcrossWeightOrder(t *testing.T) {
	p, _ := Build("a=sk-aaaa1111|40, b=sk-bbbb2222|100", "", "balance")
	first := map[string]string{}
	for i := 0; i < 500; i++ {
		sid := "ses_" + strconv.Itoa(i)
		e := p.Pick(sid, nil)
		first[sid] = e.Kid
	}
	// 同一个 sid 反复选必须落到同一个 key —— 这是缓存不被打散的前提
	for sid, kid := range first {
		if e := p.Pick(sid, nil); e.Kid != kid {
			t.Fatalf("会话 %s 从 %s 漂移到 %s", sid, kid, e.Kid)
		}
	}
}

func TestSplitSpecsZeroDisablesKey(t *testing.T) {
	specs, warns := SplitSpecsWarn("a=sk-aaaa1111|0, b=sk-bbbb2222|100")
	if len(warns) != 0 {
		t.Fatalf("|0 是合法停用语法, 不该告警: %v", warns)
	}
	if len(specs) != 2 || !specs[0].Disabled || specs[0].Weight != 0 || specs[0].Key != "sk-aaaa1111" {
		t.Fatalf("|0 应解析为 disabled + 去掉后缀的 key: %+v", specs)
	}
	if specs[1].Disabled || specs[1].Weight != 100 {
		t.Fatalf("第二项不应受影响: %+v", specs[1])
	}

	p, _ := Build("a=sk-aaaa1111|0, b=sk-bbbb2222|100", "", "balance")
	a := p.ByKid(Kid("sk-aaaa1111"))
	b := p.ByKid(Kid("sk-bbbb2222"))
	if a.State != StateDisabled || a.Weight != 0 {
		t.Fatalf("|0 条目初态应为 disabled 且权重 0: state=%s weight=%v", a.State, a.Weight)
	}
	if a.Available() {
		t.Fatal("|0 条目不该可选")
	}
	views := p.Snapshot()
	if views[0].Share != 0 || views[1].Share != 1 {
		t.Fatalf("停用条目的期望占比应 0, 剩下全归 b: %v / %v", views[0].Share, views[1].Share)
	}
	if p.Weighted() {
		t.Fatal("只有 b 参与分流时不算“按权重分摊”")
	}
	for i := 0; i < 200; i++ {
		if e := p.Pick("ses_"+strconv.Itoa(i), nil); e == nil || e.Kid != b.Kid {
			t.Fatalf("|0 条目被选中了: %+v", e)
		}
	}

	// 面板手动启用：0 权重补成 1，重新参与分流，期望占比回到 1:100。
	if _, err := p.SetState(a.Kid, "enable"); err != nil {
		t.Fatal(err)
	}
	if a.State != StateActive || a.Weight != 1 {
		t.Fatalf("启用后应 active 且权重 1: state=%s weight=%v", a.State, a.Weight)
	}
	views = p.Snapshot()
	if d := views[0].Share - 1.0/101.0; d > 1e-9 || d < -1e-9 {
		t.Fatalf("启用后期望占比 = %v, want %v", views[0].Share, 1.0/101.0)
	}
	if !p.Weighted() {
		t.Fatal("1 与 100 应算按权重分摊")
	}
}

func TestWeightedFlagOnlyWhenWeightsDiffer(t *testing.T) {
	cases := []struct {
		cfg  string
		want bool
	}{
		{"a=sk-aaaa1111, b=sk-bbbb2222", false},
		{"a=sk-aaaa1111|40, b=sk-bbbb2222|40", false},
		{"a=sk-aaaa1111|40, b=sk-bbbb2222|100", true},
		{"a=sk-aaaa1111|40, b=sk-bbbb2222", true}, // 省略 = 1
	}
	for _, c := range cases {
		p, _ := Build(c.cfg, "", "balance")
		if got := p.Weighted(); got != c.want {
			t.Fatalf("%q Weighted() = %v, want %v", c.cfg, got, c.want)
		}
	}
}

// oldRendezvousPick 复刻加权重之前的选 key 算法（取 uint64 分数最大者），
// 用来锁死“等权时升级前后选到的 key 完全一致”这个兼容性承诺。
func oldRendezvousPick(sid string, kids []string) string {
	var best string
	var bestScore uint64
	for _, kid := range kids {
		sum := sha256.Sum256([]byte(kid + "|" + sid))
		score := uint64(sum[0])<<56 | uint64(sum[1])<<48 | uint64(sum[2])<<40 |
			uint64(sum[3])<<32 | uint64(sum[4])<<24 | uint64(sum[5])<<16 |
			uint64(sum[6])<<8 | uint64(sum[7])
		if best == "" || score > bestScore {
			best, bestScore = kid, score
		}
	}
	return best
}

func TestEqualWeightsMatchOldRendezvous(t *testing.T) {
	const cfg = "a=sk-aaaa1111, b=sk-bbbb2222, c=sk-cccc3333"
	plain, _ := Build(cfg, "", "balance")
	scaled, _ := Build("a=sk-aaaa1111|40, b=sk-bbbb2222|40, c=sk-cccc3333|40", "", "balance")
	kids := []string{Kid("sk-aaaa1111"), Kid("sk-bbbb2222"), Kid("sk-cccc3333")}
	for i := 0; i < 2000; i++ {
		sid := "ses_compat_" + strconv.Itoa(i)
		want := oldRendezvousPick(sid, kids)
		if got := plain.Pick(sid, nil).Kid; got != want {
			t.Fatalf("等权(未写权重) %s 选到 %s, 旧算法是 %s", sid, got, want)
		}
		if got := scaled.Pick(sid, nil).Kid; got != want {
			t.Fatalf("等比权重 40/40/40 应与等权一致: %s 选到 %s, 旧算法是 %s", sid, got, want)
		}
	}
}

func TestLoadStateKeepsWeightAndShare(t *testing.T) {
	p, _ := Build("a=sk-aaaa1111|40, b=sk-bbbb2222|100", "", "balance")
	p.Report(p.ByKid(Kid("sk-aaaa1111")), 401, "invalid")

	p2, _ := Build("a=sk-aaaa1111|40, b=sk-bbbb2222|100", "", "balance")
	if n := p2.LoadState(p.Dump()); n != 2 {
		t.Fatalf("应恢复 2 条状态, 得到 %d", n)
	}
	a := p2.ByKid(Kid("sk-aaaa1111"))
	if a.State != StateInvalid {
		t.Fatalf("状态未恢复: %s", a.State)
	}
	if a.Weight != 40 {
		t.Fatalf("LoadState 不应改写权重: %v", a.Weight)
	}
	if got := p2.Snapshot()[0].Share; got < 40.0/140.0-1e-9 || got > 40.0/140.0+1e-9 {
		t.Fatalf("恢复后期望占比 = %v, want %v", got, 40.0/140.0)
	}
}
