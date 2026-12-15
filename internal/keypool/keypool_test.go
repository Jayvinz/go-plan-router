package keypool

import (
	"strings"
	"testing"
	"time"
)

func TestSplitSpecs(t *testing.T) {
	got := SplitSpecs("main=oc_sk_aaaa, backup=oc_sk_bbbb\nspare=oc_sk_cccc")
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
	single := SplitSpecs("oc_sk_abc==")
	if len(single) != 1 || single[0].Key != "oc_sk_abc==" || single[0].Label != "" {
		t.Fatalf("base64 风格 key 被切坏了: %+v", single)
	}
	// label 形式下，后半段里再出现的 = 属于 key
	labeled := SplitSpecs("main=sk-abcdefgh==")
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
